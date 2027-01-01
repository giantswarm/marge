package github

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"

	"github.com/google/go-github/v94/github"
)

// ErrNoCallerToken is returned when a call has no GitHub token of its caller. It is
// never an invitation to authenticate as something else: a served call
// belongs to the person who made it, and no request is answered with the
// App's identity or with a token the process happens to hold.
var ErrNoCallerToken = errors.New("not signed in: this server acts as the person calling it and it has no GitHub authorization of theirs. Sign in to the marge MCP server (core_auth_login in muster) and retry")

type callerKey struct{}

// ContextWithCallerToken carries token on ctx. An empty token is left off,
// so a later read cannot tell it from no token at all.
func ContextWithCallerToken(ctx context.Context, token string) context.Context {
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, callerKey{}, token)
}

// CallerToken returns the caller's token, or "" when ctx carries none.
func CallerToken(ctx context.Context) string {
	token, _ := ctx.Value(callerKey{}).(string)
	return token
}

// NewCallerClient returns a GitHub client authenticated with the caller's
// token, so every read and write lands as that person. It reads
// no environment variable and no App credential: the process may hold both,
// and either would make a write the bot's rather than the caller's.
func NewCallerClient(ctx context.Context) (*github.Client, error) {
	token := CallerToken(ctx)
	if token == "" {
		return nil, ErrNoCallerToken
	}
	transport := SharedTransport()
	if rejection, ok := ctx.Value(rejectionKey{}).(*TokenRejection); ok {
		transport = recordRejection{base: transport, rejection: rejection}
	}
	return github.NewClient(github.WithTransport(transport), github.WithAuthToken(token))
}

type rejectionKey struct{}

// TokenRejection records whether GitHub rejected the caller's token during a
// call.
type TokenRejection struct{ rejected atomic.Bool }

// Rejected reports whether GitHub answered a request with 401, which RFC 6750
// section 3.1 defines as an expired, revoked or otherwise invalid token.
func (r *TokenRejection) Rejected() bool { return r.rejected.Load() }

// ContextWithTokenRejection returns ctx with a record that the clients
// NewCallerClient builds from it write to.
func ContextWithTokenRejection(ctx context.Context) (context.Context, *TokenRejection) {
	rejection := &TokenRejection{}
	return context.WithValue(ctx, rejectionKey{}, rejection), rejection
}

// apiHost is the only host whose 401 speaks about the caller's token: a
// download redirects to storage hosts with credentials of their own.
const apiHost = "api.github.com"

type recordRejection struct {
	base      http.RoundTripper
	rejection *TokenRejection
}

func (r recordRejection) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusUnauthorized && req.URL.Host == apiHost {
		r.rejection.rejected.Store(true)
	}
	return resp, err
}
