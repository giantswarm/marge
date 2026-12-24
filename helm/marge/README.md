# marge

![Version: 0.1.0](https://img.shields.io/badge/Version-0.1.0-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: 0.1.0](https://img.shields.io/badge/AppVersion-0.1.0-informational?style=flat-square)

A housekeeping tool for dependency update PRs, served as an MCP server

Runs `marge serve --transport streamable-http` with its MCP tools on `/mcp`, and one CronJob per scheduled sweep. The workload, OAuth, Service, HTTPRoute, ServiceMonitor, muster registration and NetworkPolicy values come from [helm-mcp-lib](https://github.com/giantswarm/helm-mcp-lib).

## Sign-in

The MCP endpoint takes only access tokens that marge issued for itself, people sign in with the platform's OpenID Provider, and marge keeps each person's grant of its GitHub App. `server.enabled`, which is on by default, needs:

- `oauth.enabled: true`
- `oauth.authorizationServer.issuer`, marge's public https URL, reachable by the person's browser (`httpRoute`)
- `oauth.authorizationServer.openIDProvider`, marge's own client at the OpenID Provider, with the redirect URI `<issuer>/oauth/callback`
- `github.oauth.client`, the OAuth client of the GitHub App, with the callback URL `<issuer>/connect/github/callback`
- `oauth.storage.type: valkey`, so the grants survive a restart

An installation that runs the scheduled sweeps alone sets `server.enabled: false` and needs none of it.

`muster.mcpServer.enabled` registers the server with muster. muster offers its own client only to servers in its own namespace. For a registration in another namespace, let muster register one: set `OAUTH_TRUSTED_REDIRECT_URIS` in `extraEnv` to `<muster's public URL>/oauth/ns/<namespace>/callback`, and register marge under its public URL.

A CircleCI token (`circleci.tokenSecret`) is optional; it lets marge inspect private CircleCI projects and retry auto-cancelled builds.

## The scheduled sweep

`schedules` holds one entry per scheduled run, and each entry renders one CronJob. An entry names a team and a cron expression, so every team carries its own cadence, its own steps and its own suspension:

```yaml
schedules:
  - name: bumblebee-sweep
    team: bumblebee
    schedule: "0 6 * * 1-5"
  - name: atlas-sweep
    team: atlas
    schedule: "10 6 * * 1-5"
```

An entry takes the keys it does not set from `scheduleDefaults`, and overrides any of them, `activeDeadlineSeconds` included: keep the fleet default in `scheduleDefaults` and raise it on the one entry whose queue needs longer. `suspend` pauses one run and `suspendAll` pauses every run, in both cases without deleting the entry. Stagger the expressions: every run acts as the same GitHub App and shares its rate limit.

A run sweeps one team: it classifies, approves, merges, refreshes stale branches, retries cancelled builds and applies the catalogue's rules. Every one of those steps acts through the GitHub or CircleCI API, so a scheduled run writes no code to any branch. The team's policy file in `giantswarm/github` says what may merge.

The schedule acts as the App and never as a person. Set `github.app.secretName` and the CronJob mints an installation token per repository, for one hour, and stores none. Without it the chart refuses to render an enabled schedule. The App's credentials live in 1Password, in the `Team Bumblebee` vault, in the item `marge sweep GitHub App`; see [docs/github-app.md](https://github.com/giantswarm/marge/blob/main/docs/github-app.md).

Set `notices.gatewayURL` and each run posts one summary to the notices channel of the team's channel file, `teams/team-<name>.yaml`, for every team whose policy sets `summary: true`, through klaus-gateway's team-notice endpoint (`POST /notices`). The run authenticates as its own ServiceAccount: the CronJob projects a token for `notices.audience`, the gateway verifies it with a `TokenReview` and admits the ServiceAccounts its own `reviews.allowedCallers` names. The gateway holds the Slack app, so the chart holds no Slack token. A run that changed nothing posts nothing, and a team whose policy names no channel is reported in the run's log. A summary the gateway cannot take (a 5xx, or no answer in time) is retried a few times; one that still fails is logged with the summary and fails no run, while one the gateway refuses (a 4xx) fails the run. A run Kubernetes stopped at `activeDeadlineSeconds` is the exception: it posts what it had reached, and what it had not, because silence in the channel otherwise reads as "nothing changed". A scheduled run passes `--post-summary`, which a sweep by hand does not, so a manual sweep stays out of the team channels.

An entry that sets `args` passes them to the binary as the whole command line, and `tokenAudience` mounts a projected ServiceAccount token at `/var/run/secrets/kagent`. That pair is how the weekly rescue trigger will run. Keep such an entry suspended until the trigger command exists.

**Homepage:** <https://github.com/giantswarm/marge>

## Maintainers

| Name | Email | URL |
| ---- | ------ | --- |
| Giant Swarm | <team-bumblebee@giantswarm.io> |  |

## Source Code

* <https://github.com/giantswarm/marge>

## Requirements

| Repository | Name | Version |
|------------|------|---------|
| oci://gsoci.azurecr.io/charts/giantswarm | helm-mcp-lib | 0.15.0 |

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| server.enabled | bool | `true` | Run the MCP server: the Deployment and what belongs to it. Turn it off on an installation that runs the scheduled sweeps alone. |
| github.app.secretName | string | `""` | Existing Secret in the release namespace of the sweep GitHub App, with the keys `app-id`, `installation-id` and `private-key` (PEM). The scheduled sweeps act as this App and mint an installation token per repository; the MCP server never uses it. |
| github.oauth | object | `{"client":{"id":"","secretKeyRef":{"key":"clientSecret","name":""}}}` | The OAuth client of marge's GitHub App. The MCP server keeps each person's grant of the App and asks for a missing one with a URL mode elicitation of `<oauth issuer>/connect/github`. Register `<oauth issuer>/connect/github/callback` as the App's callback URL. `client.id` is the App's client ID, `client.secretKeyRef` the Secret in the release namespace with its client secret. The grants are sealed with the OAuth encryption key (`oauth.encryptionKey`) and kept in the OAuth storage (`oauth.storage`): in memory a restart asks again, in Valkey they survive it. Required with `server.enabled`, and needs `replicaCount` 1. |
| circleci.tokenSecret.name | string | `""` | Existing Secret in the release namespace with a CircleCI API token, optional: lets marge inspect private CircleCI projects and retry auto-cancelled builds. |
| circleci.tokenSecret.key | string | `"token"` | Key of the token in that Secret. |
| marge.github.app.id | string | `""` | Deprecated: use `github.app.secretName`. Numeric ID of the sweep GitHub App. |
| marge.github.app.installationId | string | `""` | Deprecated: use `github.app.secretName`. Numeric ID of the App's installation on the organization. |
| marge.github.app.privateKey | string | `""` | Deprecated: use `github.app.secretName`. PEM private key of the App, which the chart writes into a Secret. |
| marge.github.app.existingSecret | string | `""` | Deprecated: use `github.app.secretName`. Name of an existing Secret holding the App credential under the keys named below. |
| marge.github.app.idKey | string | `"github-app-id"` | Deprecated. Key of the App ID inside the Secret. |
| marge.github.app.installationIdKey | string | `"github-app-installation-id"` | Deprecated. Key of the installation ID inside the Secret. |
| marge.github.app.privateKeyKey | string | `"github-app-private-key"` | Deprecated. Key of the PEM private key inside the Secret. |
| marge.circleci.token | string | `""` | Deprecated: use `circleci.tokenSecret`. CircleCI API token, which the chart writes into a Secret. |
| marge.circleci.existingSecret | string | `""` | Deprecated: use `circleci.tokenSecret.name`. |
| marge.circleci.existingSecretKey | string | `"token"` | Deprecated: use `circleci.tokenSecret.key`. |
| notices.gatewayURL | string | `""` | klaus-gateway as reached from the pod, for example `http://klaus-gateway.agent-platform.svc:8080`. Empty posts no summary: the run does its work and reports it on its own output. |
| notices.audience | string | `"klaus-gateway"` | Audience the run projects its ServiceAccount token for; the gateway's own `reviews.audience`. |
| notices.gatewayNamespace | string | `"agent-platform"` | Namespace the gateway runs in, for the egress rule of each scheduled run. The URL is not parsed, so it is named here as well. |
| notices.gatewayPort | int | `8080` | Port the gateway serves the endpoint on, for the same egress rule. |
| suspendAll | bool | `false` | Suspend every scheduled run without deleting its entry. A single run is suspended on its own entry instead. |
| scheduleDefaults | object | `{"actions":"classify,approve,merge,refresh,retry,remedy,mark","activeDeadlineSeconds":3600,"dryRun":false,"failedJobsHistoryLimit":3,"resources":{"limits":{"cpu":1,"ephemeral-storage":"1Gi","memory":"512Mi"},"requests":{"cpu":"100m","ephemeral-storage":"50Mi","memory":"128Mi"}},"successfulJobsHistoryLimit":3,"suiteLimit":2,"timeZone":"Europe/Berlin","ttlSecondsAfterFinished":259200}` | Values every entry of schedules takes for the keys it does not set itself. |
| scheduleDefaults.timeZone | string | `"Europe/Berlin"` | IANA timezone the cron expressions are read in. |
| scheduleDefaults.actions | string | `"classify,approve,merge,refresh,retry,remedy,mark"` | Sweep steps a scheduled sweep performs. Every step here acts through the GitHub or CircleCI API; none of them writes code to a branch. |
| scheduleDefaults.dryRun | bool | `false` | Report every outcome without writing anything. Turn it on for the first runs on a new installation. |
| scheduleDefaults.suiteLimit | int | `2` | E2e suites one scheduled run may start by commenting the command Heimdall named. Every suite builds clusters on the shared test management cluster, whose Flux helm-controller stalls when too many reconcile at once; the PRs past the limit wait for a later run. 0 starts none. |
| scheduleDefaults.activeDeadlineSeconds | int | `3600` | Seconds a scheduled run may take before Kubernetes stops it. An entry of schedules overrides it for its own run. A stopped run posts what it had reached before it was stopped. |
| scheduleDefaults.successfulJobsHistoryLimit | int | `3` | Successful Jobs kept |
| scheduleDefaults.failedJobsHistoryLimit | int | `3` | Failed Jobs kept |
| scheduleDefaults.ttlSecondsAfterFinished | int | `259200` | Seconds a finished Job is kept before Kubernetes deletes it with its pod, so no run outlives the chart that made it. Three days keep the last run of a weekday schedule over a weekend. |
| scheduleDefaults.resources | object | `{"limits":{"cpu":1,"ephemeral-storage":"1Gi","memory":"512Mi"},"requests":{"cpu":"100m","ephemeral-storage":"50Mi","memory":"128Mi"}}` | Container resources of a scheduled run. The pod mounts an emptyDir on /tmp, so ephemeral-storage is bounded as well: a container that mounts one without both bounds is refused by the restricted policies. |
| schedules | list | `[]` | Scheduled runs, one CronJob each. An entry sweeps one team, so every team carries its own cadence and its own suspension. Needs github.app. Stagger the expressions: every run acts as the same GitHub App and shares its rate limit. |
| oauth | object | `{"authorizationServer":{"dynamicClientRegistration":{"enabled":true}},"enabled":false}` | OAuth 2.1 (mcp-oauth), in helm-mcp-lib's `oauth` layout. Required with `server.enabled`: the MCP endpoint takes only access tokens issued for marge, people sign in with the platform's OpenID Provider and marge keeps each person's GitHub grant (`github.oauth.client`). A deployment whose callers still forward Dex ID tokens sets `resourceServer.requireResourceAccessTokens: false` and names the issuer and accepted audiences in `resourceServer.trustedIssuers`. Dynamic client registration stays on for MCP clients that still register this way. |
| muster | object | `{"mcpServer":{"auth":{"forwardToken":false,"grantScope":"subject"},"description":"Bot pull requests (Renovate, Align files, Herald, Dependabot) of a team, with your GitHub account: list them, sweep and merge the green ones, and remedy or rescue the rest","displayName":"Marge","enabled":false,"name":"marge","timeout":120,"toolPrefix":"marge"}}` | The registration with muster. muster signs in to marge's own authorization server and files the grant under the person (`grantScope: subject`), so it forwards no ID token. A team's queue takes longer to read than muster's default timeout. |
| httpRoute | object | `{"rules":[{"matches":[{"path":{"type":"PathPrefix","value":"/"}}],"timeouts":{"request":"0s"}}]}` | The Gateway API route of the server. Its rule turns the gateway's request timeout off: a sweep answers as a stream for as long as it runs, and Envoy ends a response after 15 seconds by default. |
| networkPolicy | object | `{"egress":[{"ports":[{"port":443,"protocol":"TCP"}],"to":[{"ipBlock":{"cidr":"0.0.0.0/0"}}]}],"enabled":true,"ingress":[{"from":[{"namespaceSelector":{},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"muster"}}},{"namespaceSelector":{},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"agentgateway"}}}],"ports":[{"port":"http","protocol":"TCP"}]},{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"app.kubernetes.io/instance":"alloy-metrics","app.kubernetes.io/name":"alloy"}}}],"ports":[{"port":"metrics","protocol":"TCP"}]}]}` | The NetworkPolicies of the server and of each scheduled run. Ingress to the server: muster and agentgateway of any namespace on the `http` port, alloy-metrics on `metrics`; a scheduled run takes none. Egress: 443 everywhere, for GitHub, CircleCI and an external Dex. The chart adds the server's egress to Dex's own port and to Valkey with `oauth.enabled`, and to the OTLP collector from `observability.otel.endpoint`: the Service's namespace for an in-cluster `<svc>.<namespace>.svc` host, every address otherwise. |
| podSecurityContext | object | `{"runAsGroup":1000,"runAsUser":1000}` | The pod's security context over helm-mcp-lib's: the image runs as the named user giantswarm, which `runAsNonRoot` checks only by its numeric IDs. |
| securityContext | object | `{"runAsGroup":1000,"runAsUser":1000}` | The container's security context over helm-mcp-lib's, with the same IDs. |
| resources | object | `{"limits":{"cpu":"2","ephemeral-storage":"1Gi","memory":"512Mi"},"requests":{"cpu":"100m","ephemeral-storage":"50Mi","memory":"128Mi"}}` | Container resources of the server. One pod answers every person reading the Bot PRs page at once, and a single read runs its GitHub requests in parallel, so the CPU limit bounds how many of those a pod can hold. |
