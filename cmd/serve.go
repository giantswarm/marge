package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/giantswarm/mcp-oauth/instrumentation"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	"github.com/giantswarm/mcp-toolkit/health"
	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/google/go-github/v93/github"
	"github.com/mark3labs/mcp-go/mcp"
	mcpotel "github.com/mark3labs/mcp-go/otel"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"

	gh "github.com/giantswarm/marge/internal/github"
	"github.com/giantswarm/marge/internal/oauthserver"
	"github.com/giantswarm/marge/internal/policy"
	"github.com/giantswarm/marge/internal/pr"
	"github.com/giantswarm/marge/internal/process"
)

func init() {
	f := serveCmd.Flags()
	f.StringVar(&serveOpts.transport, "transport", transportStdio, "Transport: stdio or streamable-http")
	f.StringVar(&serveOpts.listen, "listen", envOr("MARGE_LISTEN", ":8080"), "Listen address for the streamable-http transport (MARGE_LISTEN)")
	f.StringVar(&serveOpts.listen, "http-addr", envOr("MARGE_LISTEN", ":8080"), "Listen address for the streamable-http transport")
	_ = f.MarkDeprecated("http-addr", "use --listen")
	f.StringVar(&serveOpts.mcpPath, "mcp-path", envOr("MARGE_MCP_PATH", mcpEndpoint), "Path of the MCP endpoint for the streamable-http transport (MARGE_MCP_PATH)")
	f.BoolVar(&serveOpts.enableOAuth, "enable-oauth", os.Getenv("MARGE_OAUTH_ENABLED") == "true", "Require an OAuth 2.1 access token on the MCP endpoint (mcp-oauth, configured by the OAUTH_* variables) (MARGE_OAUTH_ENABLED)")
	f.StringVar(&serveOpts.githubOAuthClientID, "github-oauth-client-id", os.Getenv("MARGE_GITHUB_OAUTH_CLIENT_ID"), "OAuth client ID of marge's GitHub App, whose grants the streamable-http server holds for each person; needs --enable-oauth (MARGE_GITHUB_OAUTH_CLIENT_ID)")
	f.StringVar(&serveOpts.githubOAuthClientSecretFile, "github-oauth-client-secret-file", os.Getenv("MARGE_GITHUB_OAUTH_CLIENT_SECRET_FILE"), "File holding the GitHub App's OAuth client secret (MARGE_GITHUB_OAUTH_CLIENT_SECRET_FILE)")
	rootCmd.AddCommand(serveCmd)
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

const (
	transportStdio          = "stdio"
	transportStreamableHTTP = "streamable-http"
	// mcpEndpoint is the default path of the MCP endpoint; /healthz and
	// /readyz answer the Kubernetes probes next to it.
	mcpEndpoint = "/mcp"
	// shutdownGrace bounds how long a stopping server waits for in-flight
	// requests -- a sweep can run for minutes, but a terminating pod gets
	// seconds.
	shutdownGrace = 10 * time.Second
)

type serveOptions struct {
	transport                   string
	listen                      string
	mcpPath                     string
	enableOAuth                 bool
	githubOAuthClientID         string
	githubOAuthClientSecretFile string
}

var serveOpts serveOptions

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start an MCP server exposing the sweep as tools",
	Long: `Start a Model Context Protocol (MCP) server.
The server exposes "list", "sweep", "remedy" and "mark", which mirror the CLI
commands of those names and return structured JSON instead of terminal
output; "rescue", which is the sweep's rescue action on one PR and returns
its handoff; and "changelog", which writes one changelog entry on a bot PR in
the team's own format.

Transports:
  stdio            JSON-RPC over stdin/stdout, for a local MCP client that
                   starts marge itself (default)
  streamable-http  the MCP Streamable HTTP transport on --listen, with the
                   endpoint at --mcp-path and liveness/readiness probes
                   at /healthz and /readyz; this is what the Helm chart runs

Sign-in of the streamable-http transport:
  With --enable-oauth, a call carries an access token issued for this server.
  People sign in with the OpenID Provider that mcp-oauth's OAUTH_* variables
  name. The server holds each person's grant of marge's GitHub App and asks for
  a missing one with its connect URL. This needs --github-oauth-client-id,
  --github-oauth-client-secret-file and OAUTH_ENCRYPTION_KEY.
  Without --enable-oauth, the bearer token of a call is the person's GitHub
  token. This is deprecated.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		// A server that finds its binary replaced cancels ctx and so stops
		// the way an interrupt would.
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, replaced := context.WithCancel(ctx)
		defer replaced()
		guard := server.WithToolHandlerMiddleware(restartGuard(watchBinary(), replaced, cmd.ErrOrStderr()))

		switch serveOpts.transport {
		case transportStdio:
			ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			// Listen answers a cancelled context with its error; stopping on
			// a signal or a replaced binary is a clean exit.
			err := server.NewStdioServer(newMCPServer(gh.NewClient, guard)).Listen(ctx, os.Stdin, os.Stdout)
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		case transportStreamableHTTP:
			flushTelemetry, err := initTelemetry(ctx)
			if err != nil {
				return err
			}
			defer flushTelemetry()
			log := slog.Default()
			oauth, err := newOAuthServer(serveOpts, log)
			if err != nil {
				return err
			}
			return serveHTTP(ctx, oauth, serveOpts, log, guard)
		default:
			return fmt.Errorf("unknown transport %q: use %s or %s", serveOpts.transport, transportStdio, transportStreamableHTTP)
		}
	},
}

// clientFactory returns the GitHub client one tool call acts with, and is
// what separates the two transports. A stdio server was started by the
// person using it, so it acts with that person's own credential; a served
// one acts with the token its caller presented and with nothing else.
type clientFactory func(context.Context) (*github.Client, error)

// toolset holds what every tool handler needs. Each tool is an adapter: it
// reads its arguments, builds one sweepRequest and hands it to run, which is
// the same engine call the sweep command makes. No tool reaches past it and
// no tool knows what kind of client it got.
type toolset struct {
	newClient clientFactory
}

// instructions tell a client's model how the tools work together.
const instructions = "marge drains the queue of bot pull requests (Renovate, Align files, Herald, Dependabot) on GitHub, as you. " +
	"Start with list for a team or query scope; it writes nothing. sweep approves and merges what the team's policy allows, remedy applies one catalogue rule to one PR, changelog adds the release note entry. " +
	"For a failure no rule fixes, rescue decides whether the PR may be fixed by hand and hands it over; record the outcome with mark. " +
	"Every tool that writes takes dry_run."

// newMCPServer builds the MCP server and its tools over newClient; the
// transport is chosen by the caller.
func newMCPServer(newClient clientFactory, options ...server.ServerOption) *server.MCPServer {
	mcpServer := server.NewMCPServer(
		"marge",
		version,
		append([]server.ServerOption{server.WithToolCapabilities(true), server.WithTracer(mcpotel.NewTracer(otel.Tracer("github.com/giantswarm/marge"))), brandmcpgo.WithGiantSwarmIcon(), server.WithInstructions(instructions), server.WithOutputSchemaValidation()}, options...)...,
	)

	tools := toolset{newClient: newClient}
	mcpServer.AddTool(listTool(), reportProgress(tools.handleList))
	mcpServer.AddTool(sweepTool(), reportProgress(tools.handleSweep))
	mcpServer.AddTool(remedyTool(), reportProgress(tools.handleRemedy))
	mcpServer.AddTool(rescueTool(), reportProgress(tools.handleRescue))
	mcpServer.AddTool(markTool(), tools.handleMark)
	mcpServer.AddTool(changelogTool(), tools.handleChangelog)

	return mcpServer
}

// Every tool spells out all four annotations. mcp-go fills an unset hint
// with the specification's default, so a hint left out ships as a claim.
// openWorldHint is true throughout: every tool reads and writes GitHub,
// which is outside this server.
func listTool() mcp.Tool {
	return mcp.NewTool("list",
		tooldescmcpgo.Describe("List the open bot PRs of a team or query scope with each PR's classification, label, bot kind and age.",
			"By default it reads back the class the last sweep stored in each PR's marge/<class> label: what the last sweep decided, not what a sweep would decide now. "+
				"refresh: true runs the sweep's classify step on a dry run instead. "+
				"unclassified means no sweep has labelled that PR, not that it needs nothing: call again with refresh: true. "+
				"Entries are grouped as the sweep reports them; rescue tooling acts on action_required only and skips an entry whose rescue is not stale."),
		scopeArguments(),
		mcp.WithArray("teams",
			mcp.Description("Several teams in one call, each under its own team file and policy, with one shared discovery; answers {\"teams\": [{team, result or error}]} in order."),
			mcp.WithStringItems(),
		),
		mcp.WithBoolean("refresh",
			mcp.Description("Classify every PR now instead of reading its stored marge/<class> label (default false); costs a PR and a check read per PR, adds evidence and policy."),
		),
		withEitherOutputSchema[SweepResult, TeamQueues](),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(true),
	)
}

func remedyTool() mcp.Tool {
	return mcp.NewTool("remedy",
		tooldescmcpgo.Describe("Remedy one bot PR: classify it and apply the catalogue rule that matches, through that rule's action and its guards.",
			"The sweep's classify, remedy and mark steps on one PR, with its guards, refusals and evidence comment; a rule's action may close the PR or rewrite required checks. "+
				"Naming a rule only removes the others from the contest: it still has to match. "+
				"When nothing matches, nothing is written and the failure is reported under unhandled."),
		mcp.WithString("pr_url",
			mcp.Required(),
			mcp.Description("The pull request, as an URL (https://github.com/OWNER/REPO/pull/NUMBER) or as OWNER/REPO#NUMBER"),
		),
		mcp.WithString("rule",
			mcp.Description("Apply this rule of the catalogue instead of letting every rule compete. The rule must still match the PR."),
		),
		mcp.WithString("team",
			mcp.Description("Decide the PR under this team's policy, from bot-prs-sweep/team-<name>.yaml in the team-file repository; without it, the company default policy."),
		),
		mcp.WithBoolean("dry_run",
			mcp.Description("Report the rule that would apply and write nothing (default: false)"),
		),
		mcp.WithOutputSchema[SweepResult](),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
}

func rescueTool() mcp.Tool {
	return mcp.NewTool("rescue",
		tooldescmcpgo.Describe("Rescue handoff for one bot PR: apply the matching catalogue rule, else decide whether the PR may be rescued.",
			"The sweep's classify, remedy, rescue and mark steps on one PR under the team's policy: a rule that matches still wins. "+
				"A PR handed over is labelled marge/rescued; the rescue is the caller's to run, and the caller records the outcome with mark, dispatched_by included. "+
				"rescue_handoff carries the PR, its failing checks with their logs, the language, where the fix is written and the weekly count left; refused names why a PR was not handed over."),
		mcp.WithString("pr_url",
			mcp.Required(),
			mcp.Description("The pull request, as an URL (https://github.com/OWNER/REPO/pull/NUMBER) or as OWNER/REPO#NUMBER"),
		),
		mcp.WithString("team",
			mcp.Required(),
			mcp.Description("The team the rescue is counted against. Its policy decides whether rescues are on, and its weekly count bounds them."),
		),
		mcp.WithBoolean("dry_run",
			mcp.Description("Return the handoff that would be made and write nothing: no label, no evidence comment, no rule action (default: false)"),
		),
		mcp.WithOutputSchema[SweepResult](),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
}

func markTool() mcp.Tool {
	return mcp.NewTool("mark",
		tooldescmcpgo.Describe("Record the outcome of an AI rescue attempt on a PR as an ai-rescue marker comment, which later sweeps report.",
			"The marker records the outcome, what the attempt cost and who started its run; every marker counts against the team's weekly rescue number. "+
				"It pins the head SHA and a fingerprint of the diff: it goes stale when the PR content changes (new version, pushed fix), but survives a rebase that leaves the diff unchanged."),
		mcp.WithString("pr_url",
			mcp.Required(),
			mcp.Description("The pull request, as an URL (https://github.com/OWNER/REPO/pull/NUMBER) or as OWNER/REPO#NUMBER"),
		),
		mcp.WithString("outcome",
			mcp.Description("Rescue outcome (default: \"failed\"): fixed (fix pushed, CI runs again), merged, failed (could not fix it), blocked (waits outside the repo)"),
			mcp.Enum(pr.RescueOutcomeFixed, pr.RescueOutcomeMerged, pr.RescueOutcomeFailed, pr.RescueOutcomeBlocked),
		),
		mcp.WithString("reason",
			mcp.Description("Short explanation of the outcome"),
		),
		mcp.WithString("tool",
			mcp.Description("Name of the tool/agent that attempted the rescue (default: \"ai\")"),
		),
		mcp.WithNumber("cost_usd",
			mcp.Description("Estimated cost of the attempt in US dollars, as the agent reported it. Left out, the marker says the cost was not reported."),
			mcp.Min(0),
		),
		mcp.WithNumber("duration_s",
			mcp.Description("How long the attempt took, in seconds"),
			mcp.Min(0),
		),
		mcp.WithString("dispatched_by",
			mcp.Description("Who started the run: the rescue handoff's triggered_by"),
		),
		mcp.WithString("run_id",
			mcp.Description("The run the attempt belongs to"),
		),
		mcp.WithBoolean("dry_run",
			mcp.Description("Return the marker that would be written, head SHA and fingerprint included, and post nothing (default: false)"),
		),
		mcp.WithOutputSchema[MarkResult](),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
}

// newOAuthServer builds the OAuth server from the OAUTH_* variables,
// or returns nil without --enable-oauth.
func newOAuthServer(o serveOptions, log *slog.Logger) (*oauthserver.Server, error) {
	if !o.enableOAuth {
		if o.githubOAuthClientID != "" || os.Getenv("OAUTH_ISSUER") != "" {
			return nil, errors.New("--github-oauth-client-id and OAUTH_ISSUER need --enable-oauth: without it the server takes GitHub tokens as bearers")
		}
		log.Warn("deprecated: the bearer token of each call is used as the person's GitHub token; set --enable-oauth and --github-oauth-client-id")
		return nil, nil
	}
	settings, err := oauthconfig.SettingsFromEnv()
	if err != nil {
		return nil, fmt.Errorf("OAuth settings: %w", err)
	}
	settings.Instrumentation, err = instrumentation.New(instrumentation.Config{
		Enabled: true, MeterProvider: otel.GetMeterProvider(), TracerProvider: otel.GetTracerProvider(),
	})
	if err != nil {
		return nil, fmt.Errorf("OAuth instrumentation: %w", err)
	}
	sealer, err := oauthconfig.NewRequestStateSealerFromEnv()
	if err != nil {
		return nil, fmt.Errorf("OAuth settings: %w", err)
	}
	return oauthserver.New(oauthserver.Config{
		Settings:  settings,
		MCPPath:   o.mcpPath,
		GitHubApp: oauthconfig.GitHubAppClientSettings{ClientID: o.githubOAuthClientID, ClientSecretFile: o.githubOAuthClientSecretFile},
		Sealer:    sealer,
		Logger:    log,
	})
}

// refuseServerFiles refuses the argument that names a file: on a served
// transport the path would be read on the server, not on the caller's machine.
func refuseServerFiles(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if request.GetString("repos_file", "") != "" {
			return mcp.NewToolResultError("repos_file is read on the machine marge runs on, so a served marge refuses it: pass the entries as repos"), nil
		}
		return next(ctx, request)
	}
}

// httpServer is the served MCP endpoint with its probes and, with OAuth, the
// routes of the OAuth server.
type httpServer struct {
	handler    http.Handler
	streamable *server.StreamableHTTPServer
	probes     *health.Health
}

// newHTTPServer routes the MCP endpoint, the probe paths and the routes of
// oauth. Everything else is a 404, so a misconfigured client gets a clear
// answer instead of an MCP error. A nil oauth takes the bearer of a call as
// the person's GitHub token.
func newHTTPServer(mcpPath string, newClient clientFactory, oauth *oauthserver.Server, options ...server.ServerOption) (*httpServer, error) {
	origins := httpx.OriginPolicyFromEnv()
	transport := []server.StreamableHTTPOption{
		server.WithEndpointPath(mcpPath),
		server.WithAllowedHosts(origins.AllowedHosts...),
	}
	// The first middleware is the outermost: the audit record covers every
	// answer, a refusal and a request for the GitHub grant included.
	options = append([]server.ServerOption{toolPolicy()}, options...)
	options = append(options, server.WithToolHandlerMiddleware(refuseServerFiles))
	if oauth != nil {
		options = append(options, server.WithToolHandlerMiddleware(oauth.RequireGitHubGrant()))
		transport = append(transport, oauth.SessionOptions()...)
	} else {
		transport = append(transport, server.WithStateLess(true), server.WithHTTPContextFunc(gh.ContextWithBearer))
	}
	streamable := server.NewStreamableHTTPServer(newMCPServer(newClient, options...), transport...)

	guard := gh.RequireBearer
	if oauth != nil {
		guard = oauth.Protect
	}
	endpoint, err := httpx.ProtectOriginWith(guard(streamable), origins)
	if err != nil {
		return nil, fmt.Errorf("%s / %s: %w", httpx.EnvAllowedHosts, httpx.EnvAllowedOrigins, err)
	}

	mux := http.NewServeMux()
	probes := health.New()
	probes.Mount(mux)
	mux.Handle(mcpPath, endpoint)
	if oauth != nil {
		mux.Handle("/", oauth.Routes())
	}
	return &httpServer{handler: mux, streamable: streamable, probes: probes}, nil
}

// serveHTTP serves the MCP server over Streamable HTTP until ctx is done or
// SIGINT/SIGTERM arrives, then drains in-flight requests for shutdownGrace.
// No write timeout is set on purpose: a sweep tool call streams for as long
// as the sweep runs.
func serveHTTP(ctx context.Context, oauth *oauthserver.Server, o serveOptions, log *slog.Logger, options ...server.ServerOption) (err error) {
	if oauth != nil {
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
			defer cancel()
			err = errors.Join(err, oauth.Shutdown(cleanupCtx))
		}()
	}
	served, err := newHTTPServer(o.mcpPath, gh.NewCallerClient, oauth, options...)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              o.listen,
		Handler:           tracing.HTTPHandler(served.handler, serviceName),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The readiness probe reaches this listener, so it answers only once the
	// server listens.
	served.probes.SetReady(true)
	log.Info("serving MCP over streamable HTTP", "version", version, "listen", o.listen, "path", o.mcpPath, "oauth", oauth != nil)
	base := func() context.Context { return context.WithoutCancel(ctx) }
	return httpx.RunWithShutdown(ctx, srv, shutdownGrace, base, func(drain context.Context) error {
		log.Info("shutting down")
		served.probes.SetReady(false)
		served.streamable.CloseSessions(drain)
		return srv.Shutdown(drain)
	})
}

// scopeArguments are the arguments that say what a call covers. list and
// sweep share them, so the two scopes -- a team, or a query -- mean the same
// thing on every tool and on the CLI.
func scopeArguments() mcp.ToolOption {
	options := []mcp.ToolOption{
		mcp.WithString("team",
			mcp.Description("Cover this team's repositories (repositories/team-<name>.yaml in the team-file repository) under the team's policy."),
		),
		mcp.WithString("query",
			mcp.Description("Narrow the scope like `marge [query]`: GitHub search text (\"typescript\", \"repo:org/repo\"), or with repos/repos_file a filter on their org/repo."),
		),
		mcp.WithString("org",
			mcp.Description("GitHub organization or user to limit the scope to"),
		),
		mcp.WithString("repos_file",
			mcp.Description("Path to a file of org/repo lines (blank lines and # comments ignored) to scan instead of searching GitHub; merged with repos, duplicates dropped."),
		),
		mcp.WithArray("repos",
			mcp.Description("org/repo entries to scan instead of searching GitHub; merged with repos_file, duplicates dropped."),
			mcp.WithStringItems(),
		),
		mcp.WithArray("prs",
			mcp.Description("Only these PRs of the scope, each a URL or OWNER/REPO#NUMBER. The scope still picks repositories and policy, so a PR outside it is refused."),
			mcp.WithStringItems(),
		),
	}
	return func(tool *mcp.Tool) {
		for _, option := range options {
			option(tool)
		}
	}
}

// sweepTool declares the sweep tool and its arguments. parseSweepRequest
// reads exactly these arguments; the serve tests keep the two in step.
func sweepTool() mcp.Tool {
	return mcp.NewTool("sweep",
		tooldescmcpgo.Describe("Sweep a team's or query's bot PRs (Renovate, Align files, Herald, Dependabot): approve and merge eligible green ones.",
			"Commits changelog entries, labels each PR marge/<class>, comments evidence and applies the matching catalogue rule (may close a PR or rewrite required checks). "+
				"Majors and unreadable updates wait for a person; a pending or unreported required check is a wait, never a bypass; a failing security check is never merged past. "+
				"stale, cancelled, ci_no_verdict and obsolete are not action_required; rescue tooling takes its PRs from rescue_handoff, returned when actions names rescue."),
		scopeArguments(),
		mcp.WithArray("teams",
			mcp.Description("Several teams, each under its own team file and policy, swept together unless they share a repository; answers {\"teams\": [...]} in order."),
			mcp.WithStringItems(),
		),
		mcp.WithBoolean("merge_auto",
			mcp.Description("Also merge PRs that have auto-merge enabled (default: false)"),
		),
		mcp.WithBoolean("dry_run",
			mcp.Description("Show what would be done without making changes (default: false). Stale PRs are still classified, but not refreshed."),
		),
		mcp.WithString("actions",
			mcp.Description("Comma-separated steps, in fixed order: classify, changelog, approve, merge, refresh, retry, remedy, mark (default all); remedy needs mark."),
		),
		mcp.WithString("security_patterns",
			mcp.Description("Comma-separated case-insensitive substrings added to the built-in list that flags failing CI checks as security-related"),
		),
		withEitherOutputSchema[SweepResult, TeamQueues](),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(true),
	)
}

// sweepRequest is what one call of the sweep tool asks for: the search
// inputs and the processing options, defaulting like the sweep CLI command.
// The repos_file argument lands in Opts.ReposFile, where the CLI flag of the
// same meaning lives.
type sweepRequest struct {
	Repos []string
	// Rule narrows the catalogue to one rule before matching. Empty runs
	// the whole catalogue, which is what a sweep does.
	Rule string
	Opts RunOptions
}

// resolveScope returns what the sweep covers: the repositories of the
// request merged with those of the scope, without duplicates, and the
// policy the scope resolves to. No repository at all means no restriction,
// so the PRs come from the GitHub search.
func (r sweepRequest) resolveScope(ctx context.Context, client *github.Client) (policy.Scope, error) {
	scope, err := r.Opts.resolveScope(ctx, client)
	if err != nil {
		return policy.Scope{}, err
	}
	scope.Repos = mergeRepos(r.Repos, scope.Repos)
	return scope, nil
}

// mergeRepos joins repository lists into one, trimmed and without
// duplicates, keeping the first spelling of each entry in order. GitHub
// treats owner and repository names case-insensitively, so the comparison
// does too. It returns nil when the lists hold no entry.
func mergeRepos(lists ...[]string) []string {
	seen := make(map[string]bool)
	var merged []string
	for _, list := range lists {
		for _, repo := range list {
			repo = strings.TrimSpace(repo)
			key := strings.ToLower(repo)
			if repo == "" || seen[key] {
				continue
			}
			seen[key] = true
			merged = append(merged, repo)
		}
	}
	return merged
}

// parseSweepRequest reads the arguments declared by sweepTool. Quiet is
// always set: stdout is the MCP stdio transport, so no table, plain-text
// results or progress chatter may be written; the JSON result carries the
// same data.
func parseSweepRequest(request mcp.CallToolRequest) (sweepRequest, error) {
	actions, err := process.ParseActions(request.GetString("actions", ""))
	if err != nil {
		return sweepRequest{}, err
	}
	req := parseScope(request)
	req.Opts.DryRun = request.GetBool("dry_run", false)
	req.Opts.MergeAuto = request.GetBool("merge_auto", false)
	req.Opts.Actions = actions
	req.Opts.SecurityPatterns = request.GetString("security_patterns", "")
	return req, req.validate()
}

// parseScope reads the arguments scopeArguments declares. Quiet is always
// set: stdout is the MCP stdio transport, so no table, plain-text results or
// progress chatter may be written; the JSON result carries the same data.
func parseScope(request mcp.CallToolRequest) sweepRequest {
	return sweepRequest{
		Repos: request.GetStringSlice("repos", nil),
		Opts: RunOptions{
			Quiet:      true,
			NoTUI:      true,
			Query:      request.GetString("query", ""),
			Team:       request.GetString("team", ""),
			Org:        request.GetString("org", ""),
			ReposFile:  request.GetString("repos_file", ""),
			PRs:        request.GetStringSlice("prs", nil),
			SuiteLimit: DefaultSuiteLimit,
		},
	}
}

// validate holds the same rule the sweep command enforces on its flags: the
// two scopes are exclusive, so a caller never believes a team's policy
// applied to a query it also passed.
func (r sweepRequest) validate() error {
	if r.Opts.Team != "" && (r.Opts.Query != "" || len(r.Repos) > 0 || r.Opts.Org != "" || r.Opts.ReposFile != "") {
		return errors.New("team is mutually exclusive with query, org, repos and repos_file")
	}
	if r.Opts.Actions.Selected(process.ActionRescue) && r.Opts.Team == "" {
		return errRescueNeedsTeam
	}
	return nil
}

// scopedPRs is what a tool starts from: the client it acts with, the login
// that client authenticates as, the PRs of the request's scope and the
// repositories the discovery could not list.
type scopedPRs struct {
	client *github.Client
	login  string
	prs    []pr.PRInfo
	// gone are the named PRs that merged or closed since the caller read
	// the list it named them from.
	gone  []gonePR
	found discovery
}

// discover resolves the request's scope and finds the PRs it covers. It
// records the resolved policies on the request, so the engine decides every
// PR under the policy the scope resolved to.
func (t toolset) discover(ctx context.Context, req *sweepRequest) (scopedPRs, error) {
	client, err := t.newClient(ctx)
	if err != nil {
		return scopedPRs{}, err
	}

	scope, err := req.resolveScope(ctx, client)
	if err != nil {
		return scopedPRs{}, err
	}
	req.Opts.useScope(scope)

	login, err := gh.AuthenticatedLogin(ctx, client)
	if err != nil {
		return scopedPRs{}, err
	}

	repos, err := scopeRepos(scope.Repos, req.Opts.PRs)
	if err != nil {
		return scopedPRs{}, err
	}

	found, err := searchPRs(ctx, client, req.Opts.Query, login, repos, req.Opts.Parallel)
	if err != nil {
		return scopedPRs{}, fmt.Errorf("searching PRs: %w", err)
	}
	prs, gone, err := selectPRs(ctx, client, filterByOrg(found.PRs, req.Opts.Org), req.Opts.PRs, repos)
	if err != nil {
		return scopedPRs{}, err
	}

	return scopedPRs{client: client, login: login, prs: prs, gone: gone, found: found}, nil
}

// run is the one engine call behind list, sweep and remedy. It resolves the
// scope and its policy, searches the PRs, narrows them, loads the rule
// catalogue and processes them, exactly as the sweep command does. What a
// tool changes is the request it hands in, never the path it runs.
func (t toolset) run(ctx context.Context, req sweepRequest) (SweepResult, error) {
	scoped, err := t.discover(ctx, &req)
	if err != nil {
		return SweepResult{}, err
	}
	client, login, prs, found := scoped.client, scoped.login, scoped.prs, scoped.found

	catalogue, rulesReport := loadRules(ctx, client, RulesSource{}, req.Opts.Parallel)
	if req.Rule != "" {
		catalogue, err = catalogue.Only(req.Rule)
		if err != nil {
			return SweepResult{}, err
		}
		rulesReport.Loaded = len(catalogue.Rules)
	}
	req.Opts.Rules = catalogue

	status, err := processOnceWithStatus(ctx, client, login, prs, req.Opts)
	if err != nil {
		return SweepResult{}, fmt.Errorf("processing PRs: %w", err)
	}
	reportGone(status, scoped.gone)
	return buildSweepResult(status, found.Failed, rulesReport), nil
}

// toolError renders a call that failed.
func toolError(ctx context.Context, err error) *mcp.CallToolResult {
	return mcp.NewToolResultError(errorText(ctx, err))
}

// errorText is what a caller reads of a failure. A rate refusal reads the
// same whichever request met it, GET /user or the hundredth check read, so
// the caller can tell it from other failures by its words and read the
// reset time off it.
func errorText(ctx context.Context, err error) string {
	if short, ok := errors.AsType[*gh.RateBudgetShort](err); ok {
		return short.Error()
	}
	if exhausted, ok := gh.AsRateLimit(ctx, err); ok {
		return exhausted.Error()
	}
	return err.Error()
}

// result renders a value as the tool's structured content, with its JSON as
// text for a client that reads no structured content.
func result(value any) (*mcp.CallToolResult, error) {
	return mcp.NewToolResultStructuredOnly(value), nil
}

// withEitherOutputSchema declares a tool that answers an A or a B.
func withEitherOutputSchema[A, B any]() mcp.ToolOption {
	return func(tool *mcp.Tool) {
		var a, b mcp.Tool
		mcp.WithOutputSchema[A]()(&a)
		mcp.WithOutputSchema[B]()(&b)
		schema, err := json.Marshal(map[string]any{"type": "object", "anyOf": []any{a.OutputSchema, b.OutputSchema}})
		if err != nil {
			panic(err)
		}
		mcp.WithRawOutputSchema(schema)(tool)
	}
}

// listRequest is what one call of the list tool asks the engine for: the
// classify step alone, on a dry run, so the call writes nothing. The stored
// read runs no action and takes the scope from it alone.
func listRequest(request mcp.CallToolRequest) (sweepRequest, error) {
	req := parseScope(request)
	req.Opts.DryRun = true
	req.Opts.NoTUI = true
	req.Opts.Actions = process.ActionSet{process.ActionClassify: true}
	return req, req.validate()
}

func (t toolset) handleList(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	refresh := request.GetBool("refresh", false)
	if teams := request.GetStringSlice("teams", nil); len(teams) > 0 {
		if err := validateTeamsScope(request); err != nil {
			return toolError(ctx, err), nil
		}
		queues, err := t.listTeams(ctx, teams, refresh)
		if err != nil {
			return toolError(ctx, err), nil
		}
		return result(queues)
	}

	req, err := listRequest(request)
	if err != nil {
		return toolError(ctx, err), nil
	}
	run := t.listStored
	if refresh {
		run = t.run
	}
	sweepResult, err := run(ctx, req)
	if err != nil {
		return toolError(ctx, err), nil
	}
	return result(sweepResult)
}

// listStored reports the classification the last sweep stored on each PR
// instead of deciding it again. The classification lives in the PR's
// marge/<class> label, which the discovery already carries, so the whole
// list costs the discovery and nothing more: no check read, no PR read.
//
// What the label cannot say, the entry leaves out. Several states share one
// label, so the state is the class's representative; the evidence, the
// update type, the resolved policy and any prior rescue attempt each need
// the PR itself and stay empty. A PR no sweep has labelled has no stored
// classification, so it is reported as unclassified rather than guessed at.
func (t toolset) listStored(ctx context.Context, req sweepRequest) (SweepResult, error) {
	scoped, err := t.discover(ctx, &req)
	if err != nil {
		return SweepResult{}, err
	}
	status := storedStatus(scoped.prs)
	reportGone(status, scoped.gone)
	return buildSweepResult(status, scoped.found.Failed, nil), nil
}

// storedStatus reads each PR's stored classification out of its labels.
func storedStatus(prs []pr.PRInfo) *pr.PRStatus {
	status := pr.NewPRStatus()
	for _, info := range prs {
		idx := status.Add(info)
		status.SetClassification(idx, pr.DiscoveredKind(info), "")
		label, class := pr.StoredClass(info.Labels)
		state, classified := pr.ClassState(class)
		if !classified {
			status.Update(idx, pr.StatusUnclassified, "no sweep has classified this PR")
			continue
		}
		status.Update(idx, state, "stored by the last sweep")
		status.SetLabel(idx, label)
	}
	return status
}

func (t toolset) handleSweep(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	req, err := parseSweepRequest(request)
	if err != nil {
		return toolError(ctx, err), nil
	}
	if teams := request.GetStringSlice("teams", nil); len(teams) > 0 {
		if err := validateTeamsScope(request); err != nil {
			return toolError(ctx, err), nil
		}
		sweeps, err := t.sweepTeams(ctx, teams, req)
		if err != nil {
			return toolError(ctx, err), nil
		}
		return result(sweeps)
	}
	sweepResult, err := t.run(ctx, req)
	if err != nil {
		return toolError(ctx, err), nil
	}
	return result(sweepResult)
}

// remedyRequest is what one call of the remedy tool asks the engine for: the
// classify, remedy and mark steps on the one PR it names. mark comes with
// remedy because the once-per-change guard reads the evidence marker.
func remedyRequest(request mcp.CallToolRequest) (sweepRequest, error) {
	prRef := request.GetString("pr_url", "")
	owner, repo, _, err := pr.ParsePRRef(prRef)
	if err != nil {
		return sweepRequest{}, err
	}
	if owner == "" || repo == "" {
		return sweepRequest{}, fmt.Errorf("not a pull request reference: %s", prRef)
	}
	return sweepRequest{
		Rule: request.GetString("rule", ""),
		Opts: RunOptions{
			Quiet:      true,
			NoTUI:      true,
			DryRun:     request.GetBool("dry_run", false),
			Team:       request.GetString("team", ""),
			PRs:        []string{prRef},
			Actions:    process.ActionSet{process.ActionClassify: true, process.ActionRemedy: true, process.ActionMark: true},
			SuiteLimit: DefaultSuiteLimit,
		},
	}, nil
}

// rescueRequest is the sweep's rescue action on one PR, under the team's
// policy. The team is required: a rescue is counted against a team's week.
func rescueRequest(request mcp.CallToolRequest) (sweepRequest, error) {
	team := request.GetString("team", "")
	if team == "" {
		return sweepRequest{}, errRescueNeedsTeam
	}
	req, err := remedyRequest(request)
	if err != nil {
		return sweepRequest{}, err
	}
	req.Rule = ""
	req.Opts.Team = team
	req.Opts.Actions = process.ActionSet{process.ActionClassify: true, process.ActionRemedy: true, process.ActionRescue: true, process.ActionMark: true}
	return req, nil
}

func (t toolset) handleRescue(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	req, err := rescueRequest(request)
	if err != nil {
		return toolError(ctx, err), nil
	}
	sweepResult, err := t.run(ctx, req)
	if err != nil {
		return toolError(ctx, err), nil
	}
	return result(sweepResult)
}

func (t toolset) handleRemedy(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	req, err := remedyRequest(request)
	if err != nil {
		return toolError(ctx, err), nil
	}
	sweepResult, err := t.run(ctx, req)
	if err != nil {
		return toolError(ctx, err), nil
	}
	return result(sweepResult)
}

// MarkResult is the marker one mark call wrote, or would write on a dry run.
type MarkResult struct {
	Owner    string `json:"owner"`
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	Outcome  string `json:"outcome"`
	Tool     string `json:"tool"`
	HeadSHA  string `json:"head_sha"`
	At       string `json:"at"`
	DryRun   bool   `json:"dry_run"`
	PatchID  string `json:"patch_id,omitempty"`
	ChangeID string `json:"change_id,omitempty"`
	// CostUSD is absent when no cost was reported.
	CostUSD      *float64 `json:"cost_usd,omitempty"`
	DurationS    int      `json:"duration_s,omitempty"`
	DispatchedBy string   `json:"dispatched_by,omitempty"`
	RunID        string   `json:"run_id,omitempty"`
}

func (t toolset) handleMark(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	req := parseMarkRequest(request)

	client, err := t.newClient(ctx)
	if err != nil {
		return toolError(ctx, err), nil
	}

	marker, owner, repo, number, err := markRescue(ctx, client, req)
	if err != nil {
		return toolError(ctx, err), nil
	}

	return result(MarkResult{
		Owner: owner, Repo: repo, Number: number,
		Outcome: marker.Outcome, Tool: marker.Tool, HeadSHA: marker.HeadSHA,
		At: marker.At.Format(time.RFC3339), DryRun: req.DryRun,
		PatchID: marker.PatchID, ChangeID: marker.ChangeID,
		CostUSD: marker.CostUSD, DurationS: marker.DurationS,
		DispatchedBy: marker.DispatchedBy, RunID: marker.RunID,
	})
}

// parseMarkRequest reads the arguments markTool declares. A cost left out
// is a cost not reported, which is not a cost of zero.
func parseMarkRequest(request mcp.CallToolRequest) markRequest {
	req := markRequest{
		PRRef:        request.GetString("pr_url", ""),
		Outcome:      request.GetString("outcome", pr.RescueOutcomeFailed),
		Reason:       request.GetString("reason", ""),
		Tool:         request.GetString("tool", "ai"),
		DryRun:       request.GetBool("dry_run", false),
		Duration:     time.Duration(request.GetInt("duration_s", 0)) * time.Second,
		DispatchedBy: request.GetString("dispatched_by", ""),
		RunID:        request.GetString("run_id", ""),
	}
	if _, ok := request.GetArguments()["cost_usd"]; ok {
		cost := request.GetFloat("cost_usd", 0)
		req.CostUSD = &cost
	}
	return req
}
