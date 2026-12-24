{{/*
marge's arguments, as a YAML list.
*/}}
{{- define "marge.args" -}}
{{- $service := include "helm-mcp-lib.service.values" . | fromJson -}}
{{- if $service.mcpPort -}}
{{- fail "marge serves its probes and MCP on one listener: use service.port" -}}
{{- end -}}
- serve
- --transport=streamable-http
- --listen=:{{ int $service.port }}
- --mcp-path={{ (include "helm-mcp-lib.mcp.values" . | fromJson).path }}
{{- if (include "helm-mcp-lib.oauth.values" . | fromJson).enabled }}
- --enable-oauth=true
{{- end }}
{{- with (include "marge.githubOAuthClient" . | fromJson).id }}
- --github-oauth-client-id={{ . }}
- --github-oauth-client-secret-file=/etc/marge/github-oauth-client/client-secret
{{- end }}
{{- end -}}

{{/*
The OAuth client of marge's GitHub App, as JSON {id, secretKeyRef}; {} without
oauth.enabled, where the bearer of a call is the person's GitHub token. Fails
on a sign-in the chart cannot run: the client and oauth.enabled need each
other, the connect flow signs the person in at marge's own authorization
server, and an MCP session is kept in the pod.
*/}}
{{- define "marge.githubOAuthClient" -}}
{{- $client := .Values.github.oauth.client -}}
{{- $oauth := include "helm-mcp-lib.oauth.values" . | fromJson -}}
{{- if $oauth.enabled -}}
{{- $id := required "github.oauth.client.id is required with oauth.enabled: marge acts on GitHub with each person's grant of its App" $client.id -}}
{{- $name := required "github.oauth.client.secretKeyRef.name is required with github.oauth.client.id" $client.secretKeyRef.name -}}
{{- $key := required "github.oauth.client.secretKeyRef.key is required with github.oauth.client.id" $client.secretKeyRef.key -}}
{{- if not $oauth.authorizationServer.enabled -}}
{{- fail "github.oauth.client needs oauth.authorizationServer.enabled: the connect flow signs the person in there" -}}
{{- end -}}
{{- if ne (int (include "helm-mcp-lib.workload.values" . | fromJson).replicaCount) 1 -}}
{{- fail "github.oauth.client needs replicaCount 1: an MCP session is kept in the pod" -}}
{{- end -}}
{{- toJson (dict "id" $id "secretKeyRef" (dict "name" $name "key" $key)) -}}
{{- else -}}
{{- if or $client.id $client.secretKeyRef.name -}}
{{- fail "github.oauth.client needs oauth.enabled: a grant is kept under the person's verified identity" -}}
{{- end -}}
{{- toJson dict -}}
{{- end -}}
{{- end -}}

{{/*
Name of one scheduled sweep. Takes a dict of "context" and "component".
*/}}
{{- define "marge.cronName" -}}
{{- printf "%s-%s" (include "helm-mcp-lib.fullname" .context) .component | trunc 52 | trimSuffix "-" }}
{{- end }}

{{/*
Name of the ServiceAccount of one scheduled sweep.
*/}}
{{- define "marge.cronServiceAccountName" -}}
{{- include "marge.cronName" . }}
{{- end }}

{{/*
Name of the Secret the chart writes for inline tokens.
*/}}
{{- define "marge.tokenSecretName" -}}
{{- printf "%s-tokens" (include "helm-mcp-lib.fullname" .) }}
{{- end }}

{{/*
Whether the chart writes its own token Secret: at least one inline credential
is set and not overridden by an existing Secret.
*/}}
{{- define "marge.writesTokenSecret" -}}
{{- if or (include "marge.writesCircleCIToken" .) (include "marge.writesAppCredential" .) -}}
true
{{- end -}}
{{- end }}

{{- define "marge.writesCircleCIToken" -}}
{{- if and .Values.marge.circleci.token (not .Values.marge.circleci.existingSecret) -}}true{{- end -}}
{{- end }}

{{- define "marge.writesAppCredential" -}}
{{- if and .Values.marge.github.app.privateKey (not .Values.marge.github.app.existingSecret) -}}true{{- end -}}
{{- end }}

{{/*
Environment of the team summaries. Renders nothing when no gateway is
configured, and the run then posts no summary.
*/}}
{{- define "marge.noticesEnv" -}}
{{- if .Values.notices.gatewayURL -}}
- name: MARGE_NOTICES_URL
  value: {{ .Values.notices.gatewayURL | quote }}
- name: MARGE_NOTICES_TOKEN_FILE
  value: /var/run/secrets/klaus-gateway/token
{{- end }}
{{- end }}

{{/*
The scheduled runs of this release, as a YAML list. One entry renders one
CronJob and one ServiceAccount, so the CronJob template and the RBAC
template read the same list.

An entry of .Values.schedules takes the missing keys from
.Values.scheduleDefaults.
*/}}
{{- define "marge.schedules" -}}
{{- $entries := list }}
{{- $names := list }}
{{- range $entry := .Values.schedules }}
{{- if has $entry.name $names }}
{{- fail (printf "two entries of schedules are named %s: the name is what tells two runs of one team apart, and it names their resources." $entry.name) }}
{{- end }}
{{- $names = append $names $entry.name }}
{{- $merged := mergeOverwrite (deepCopy $.Values.scheduleDefaults) $entry }}
{{- /* mergeOverwrite skips empty values on some Helm versions: an explicit 0 is taken from the entry by key. */}}
{{- range $key := list "successfulJobsHistoryLimit" "failedJobsHistoryLimit" "suiteLimit" }}
{{- if hasKey $entry $key }}
{{- $_ := set $merged $key (get $entry $key) }}
{{- end }}
{{- end }}
{{- $entries = append $entries $merged }}
{{- end }}
{{- toYaml $entries }}
{{- end }}

{{/*
Refuses a scheduled run the chart cannot render, and names the entry.
*/}}
{{- define "marge.checkSchedule" -}}
{{- $entry := .entry }}
{{- if not $entry.name }}
{{- fail "every entry of schedules needs a name: it names the CronJob and its ServiceAccount." }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $entry.name) }}
{{- fail (printf "schedule entry %s has a name that cannot name a resource: use lowercase letters, digits and dashes." $entry.name) }}
{{- end }}
{{- $full := printf "%s-%s" (include "helm-mcp-lib.fullname" .context) $entry.name }}
{{- if ne $full (include "marge.cronName" (dict "context" .context "component" $entry.name)) }}
{{- fail (printf "schedule entry %s makes a resource name of %d characters, and a CronJob name holds 52: a cut name collides with the next entry." $entry.name (len $full)) }}
{{- end }}
{{- if not $entry.schedule }}
{{- fail (printf "schedule entry %s needs a cron expression in schedule." $entry.name) }}
{{- end }}
{{- $known := list "name" "team" "schedule" "timeZone" "suspend" "actions" "dryRun" "suiteLimit" "args" "tokenAudience" "activeDeadlineSeconds" "successfulJobsHistoryLimit" "failedJobsHistoryLimit" "ttlSecondsAfterFinished" "resources" }}
{{- range $key, $_ := $entry }}
{{- if not (has $key $known) }}
{{- fail (printf "schedule entry %s sets %s, which is not a key of a scheduled run: %s." $entry.name $key (join ", " $known)) }}
{{- end }}
{{- end }}
{{- if and (not $entry.team) (not $entry.args) }}
{{- fail (printf "schedule entry %s needs a team: the sweep it runs names one team, or args gives the whole command line." $entry.name) }}
{{- end }}
{{- if not (include "marge.githubApp" .context | fromJson).name }}
{{- fail (printf "schedule entry %s needs the sweep App: set github.app.secretName. A scheduled run acts as the sweep App and never as a person." $entry.name) }}
{{- end }}
{{- end }}

{{/*
The sweep App's credential, as JSON {name, idKey, installationIdKey,
privateKeyKey}: the Secret and its keys; no name while none is configured.
github.app.secretName, else the deprecated marge.github.app.
*/}}
{{- define "marge.githubApp" -}}
{{- $legacy := .Values.marge.github.app -}}
{{- $legacyName := $legacy.existingSecret -}}
{{- if and (not $legacyName) $legacy.privateKey -}}
{{- $legacyName = include "marge.tokenSecretName" . -}}
{{- end -}}
{{- with .Values.github.app.secretName -}}
{{- if $legacyName -}}
{{- fail "configure only one of github.app and the deprecated marge.github.app" -}}
{{- end -}}
{{- toJson (dict "name" . "idKey" "app-id" "installationIdKey" "installation-id" "privateKeyKey" "private-key") -}}
{{- else -}}
{{- toJson (dict "name" $legacyName "idKey" $legacy.idKey "installationIdKey" $legacy.installationIdKey "privateKeyKey" $legacy.privateKeyKey) -}}
{{- end -}}
{{- end -}}

{{/*
Environment of the App credential. The private key is a file and never an
environment variable: a PEM in the environment shows up in every process
listing of the pod.
*/}}
{{- define "marge.appEnv" -}}
{{- $app := include "marge.githubApp" . | fromJson -}}
- name: MARGE_GITHUB_APP_ID
  valueFrom:
    secretKeyRef:
      name: {{ $app.name }}
      key: {{ $app.idKey }}
- name: MARGE_GITHUB_APP_INSTALLATION_ID
  valueFrom:
    secretKeyRef:
      name: {{ $app.name }}
      key: {{ $app.installationIdKey }}
- name: MARGE_GITHUB_APP_PRIVATE_KEY_FILE
  value: /etc/marge/github-app/private-key.pem
{{- end }}

{{/*
Environment of the CircleCI token, which is optional everywhere:
circleci.tokenSecret, else the deprecated marge.circleci.
*/}}
{{- define "marge.circleciEnv" -}}
{{- $secret := .Values.circleci.tokenSecret -}}
{{- $legacy := .Values.marge.circleci -}}
{{- if or $legacy.existingSecret $legacy.token -}}
{{- if $secret.name -}}
{{- fail "configure only one of circleci.tokenSecret and the deprecated marge.circleci" -}}
{{- end -}}
{{- $secret = ternary (dict "name" $legacy.existingSecret "key" $legacy.existingSecretKey) (dict "name" (include "marge.tokenSecretName" .) "key" "circleci-token") (ne $legacy.existingSecret "") -}}
{{- end -}}
{{- if $secret.name -}}
- name: CIRCLECI_CLI_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $secret.name }}
      key: {{ $secret.key }}
{{- end }}
{{- end }}

{{/*
Labels the pods of one scheduled run are selected by. Their name label is not
the server's: helm-mcp-lib's Service, NetworkPolicy and ServiceMonitor select
the server by name and instance alone. Takes a dict of "context" and "entry".
*/}}
{{- define "marge.scheduleSelectorLabels" -}}
app.kubernetes.io/name: {{ printf "%s-sweep" (include "helm-mcp-lib.name" .context | trunc 57 | trimSuffix "-") }}
app.kubernetes.io/instance: {{ .context.Release.Name | quote }}
app.kubernetes.io/component: {{ .entry.name }}
{{- end }}

{{/*
Labels of one scheduled run. The team it sweeps is a label, so an alert on a
failed run groups by team without reading the entry's name. Takes a dict of
"context" and "entry".
*/}}
{{- define "marge.scheduleLabels" -}}
{{- $labels := mergeOverwrite (include "helm-mcp-lib.labels" .context | fromYaml) (include "marge.scheduleSelectorLabels" . | fromYaml) -}}
{{- with .entry.team -}}
{{- $_ := set $labels "marge.giantswarm.io/team" . -}}
{{- end -}}
{{- toYaml $labels -}}
{{- end }}

{{/*
A URL's host as egress, as JSON {namespace, port}: the namespace of an
in-cluster Service host (<svc>.<ns>.svc[.cluster.local]), empty for any other
host; the URL's port, else defaultPort. Call with dict url and defaultPort.
*/}}
{{- define "marge.urlEgress" -}}
{{- $url := urlParse .url -}}
{{- $hostPort := splitList ":" $url.host -}}
{{- $port := ternary (last $hostPort) (toString .defaultPort) (gt (len $hostPort) 1) -}}
{{- $labels := splitList "." (first $hostPort) -}}
{{- $namespace := "" -}}
{{- if and (ge (len $labels) 3) (eq (index $labels 2) "svc") -}}
{{- $namespace = index $labels 1 -}}
{{- end -}}
{{- toJson (dict "namespace" $namespace "port" (int $port)) -}}
{{- end -}}

{{/*
The egress rules the chart derives from its endpoints, as a JSON list of
NetworkPolicyEgressRules: Dex's port from the OpenID Provider's issuer (else
443 for https, 80 for http) with oauth.enabled, and the OTLP collector's port
from observability.otel.endpoint (else 4317 for grpc, 4318 for http/protobuf).
Valkey's port comes from oauth.storage.valkey.address (else 6379) while it is
the storage. Each goes to the Service's namespace for an in-cluster host, to
every address otherwise.
*/}}
{{- define "marge.derivedEgress" -}}
{{- $targets := list -}}
{{- $oauth := include "helm-mcp-lib.oauth.values" . | fromJson -}}
{{- if $oauth.enabled -}}
{{- $identity := dig "identity" dict (.Values.global | default dict) -}}
{{- with $oauth.authorizationServer.openIDProvider.issuer | default (dig "issuerUrl" "" $identity) -}}
{{- $targets = append $targets (include "marge.urlEgress" (dict "url" . "defaultPort" (ternary 80 443 (hasPrefix "http://" .))) | fromJson) -}}
{{- end -}}
{{- end -}}
{{- if $oauth.enabled -}}
{{- $storage := include "helm-mcp-lib.oauth.storage" . | fromJson -}}
{{- if eq $storage.type "valkey" -}}
{{- $targets = append $targets (include "marge.urlEgress" (dict "url" (printf "valkey://%s" $storage.valkey.address) "defaultPort" 6379) | fromJson) -}}
{{- end -}}
{{- end -}}
{{- $otel := dig "otel" dict (.Values.observability | default dict) -}}
{{- with $otel.endpoint -}}
{{- $url := ternary . (printf "grpc://%s" .) (contains "://" .) -}}
{{- $targets = append $targets (include "marge.urlEgress" (dict "url" $url "defaultPort" (ternary 4318 4317 (hasPrefix "http/" ($otel.protocol | default "grpc")))) | fromJson) -}}
{{- end -}}
{{- $rules := list -}}
{{- range $targets -}}
{{- $peer := dict "ipBlock" (dict "cidr" "0.0.0.0/0") -}}
{{- if .namespace -}}
{{- $peer = dict "namespaceSelector" (dict "matchLabels" (dict "kubernetes.io/metadata.name" .namespace)) -}}
{{- end -}}
{{- $rules = append $rules (dict "to" (list $peer) "ports" (list (dict "port" (int .port) "protocol" "TCP"))) -}}
{{- end -}}
{{- toJson $rules -}}
{{- end -}}
