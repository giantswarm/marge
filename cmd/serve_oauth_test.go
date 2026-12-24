package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giantswarm/mcp-oauth/oauthtest"
	"github.com/giantswarm/mcp-oauth/security"
	"github.com/stretchr/testify/require"

	gh "github.com/giantswarm/marge/internal/github"
)

const oauthIssuer = "https://marge.test"

// oauthServer serves marge with OAuth configured from the environment
// and returns the URL of its MCP endpoint.
func oauthServer(t *testing.T, idp *oauthtest.IdP) string {
	t.Helper()
	key, err := security.GenerateKey()
	require.NoError(t, err)
	secret := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secret, []byte("app-secret"), 0o600))
	for name, value := range idp.Env() {
		t.Setenv(name, value)
	}
	t.Setenv("OAUTH_ISSUER", oauthIssuer)
	t.Setenv("OAUTH_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(key))
	t.Setenv("OAUTH_TRUSTED_ISSUERS", idp.TrustedIssuers(t, []string{"muster"}, map[string]any{
		"openIDProvider": true, "acceptedTypHeaders": []string{"", "JWT"}, "allowPrivateIPJWKSHosts": []string{oauthtest.IssuerHost},
	}))

	oauth, err := newResourceServer(serveOptions{enableOAuth: true, mcpPath: mcpEndpoint, githubOAuthClientID: "Iv1.app", githubOAuthClientSecretFile: secret}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.NotNil(t, oauth)
	t.Cleanup(func() { _ = oauth.Shutdown(context.WithoutCancel(t.Context())) })
	served, err := newHTTPServer(mcpEndpoint, gh.NewCallerClient, oauth)
	require.NoError(t, err)
	t.Cleanup(func() { served.streamable.CloseSessions(context.WithoutCancel(t.Context())) })
	srv := httptest.NewServer(served.handler)
	t.Cleanup(srv.Close)
	return srv.URL + mcpEndpoint
}

func postMCP(t *testing.T, url, bearer, session, body string) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Authorization", "Bearer "+bearer)
	if session != "" {
		request.Header.Set("Mcp-Session-Id", session)
		request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response, string(raw)
}

func TestServeOAuth_asksForTheGitHubGrant(t *testing.T) {
	idp := oauthtest.New(t)
	url := oauthServer(t, idp)
	person := idp.IDToken(t, []string{"muster"}, nil)

	refused, _ := postMCP(t, url, "ghu_token", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	require.Equal(t, http.StatusUnauthorized, refused.StatusCode, "a GitHub token is not a bearer of this server")

	for name, tc := range map[string]struct {
		capabilities string
		asks         bool
	}{
		"a client with URL mode is asked":           {`{"elicitation":{"url":{}}}`, true},
		"a client without it gets no URL to act on": {`{}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			initialized, body := postMCP(t, url, person, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":`+tc.capabilities+`,"clientInfo":{"name":"test","version":"0"}}}`)
			require.Equal(t, http.StatusOK, initialized.StatusCode, body)

			_, body = postMCP(t, url, person, initialized.Header.Get("Mcp-Session-Id"), `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list","arguments":{"team":"bumblebee"}}}`)
			if !tc.asks {
				require.Contains(t, body, `"isError":true`)
				require.NotContains(t, body, "/connect/github")
				return
			}
			var reply struct {
				Error struct {
					Code int             `json:"code"`
					Data json.RawMessage `json:"data"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(body[strings.Index(body, "{"):], "data: ")), &reply), body)
			require.Equal(t, -32042, reply.Error.Code, body)
			require.Contains(t, string(reply.Error.Data), oauthIssuer+"/connect/github?link=")
		})
	}
}

func TestServe_refusesAFileOfTheServer(t *testing.T) {
	served, err := newHTTPServer(mcpEndpoint, gh.NewCallerClient, nil)
	require.NoError(t, err)
	t.Cleanup(func() { served.streamable.CloseSessions(context.WithoutCancel(t.Context())) })
	srv := httptest.NewServer(served.handler)
	t.Cleanup(srv.Close)

	initialized, _ := postMCP(t, srv.URL+mcpEndpoint, "ghu_token", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`)
	_, body := postMCP(t, srv.URL+mcpEndpoint, "ghu_token", initialized.Header.Get("Mcp-Session-Id"), `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list","arguments":{"repos_file":"/etc/passwd"}}}`)
	require.Contains(t, body, "pass the entries as repos")
}

func TestNewResourceServer_withoutOAuth(t *testing.T) {
	t.Setenv("OAUTH_ISSUER", "")
	log := slog.New(slog.DiscardHandler)
	oauth, err := newResourceServer(serveOptions{}, log)
	require.NoError(t, err)
	require.Nil(t, oauth)
	_, err = newResourceServer(serveOptions{githubOAuthClientID: "Iv1.app"}, log)
	require.ErrorContains(t, err, "--enable-oauth")
	t.Setenv("OAUTH_ISSUER", oauthIssuer)
	_, err = newResourceServer(serveOptions{}, log)
	require.ErrorContains(t, err, "--enable-oauth")
}
