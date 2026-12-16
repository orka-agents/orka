{{/*
Select AI worker grants and keep delegated context-token calls scope-enforced.
*/}}
{{- define "orka.aiWorkerRBACProfile" -}}
{{- $profile := "default" -}}
{{- if hasKey .Values.workers.ai "rbacProfile" -}}
{{- $profile = .Values.workers.ai.rbacProfile -}}
{{- end -}}
{{- if not (kindIs "string" $profile) -}}
{{- fail "workers.ai.rbacProfile must be default or restricted" -}}
{{- end -}}
{{- if not (has $profile (list "default" "restricted")) -}}
{{- fail "workers.ai.rbacProfile must be default or restricted" -}}
{{- end -}}
{{- if eq $profile "restricted" -}}
{{- if not .Values.rbac.create -}}
{{- fail "workers.ai.rbacProfile=restricted requires rbac.create=true" -}}
{{- end -}}
{{- $context := .Values.controller.contextToken | default dict -}}
{{- if and $context.authzMode (ne $context.authzMode "enforce") -}}
{{- fail "restricted AI workers require controller-wide context-token enforcement; controller.contextToken.authzMode cannot be off or audit" -}}
{{- end -}}
{{- end -}}
{{- $profile -}}
{{- end -}}

{{/*
Expand the name of the chart.
*/}}
{{- define "orka.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "orka.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "orka.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "orka.labels" -}}
helm.sh/chart: {{ include "orka.chart" . }}
{{ include "orka.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- with .Values.labels }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "orka.selectorLabels" -}}
app.kubernetes.io/name: {{ include "orka.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "orka.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "orka.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Create release-scoped worker ServiceAccount names. Reserve room for each
suffix so long release names cannot collapse all trust tiers to one name.
*/}}
{{- define "orka.aiWorkerServiceAccountName" -}}
{{- printf "%s-ai-worker" (include "orka.fullname" . | trunc 53 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "orka.vendorWorkerServiceAccountName" -}}
{{- printf "%s-vendor-worker" (include "orka.fullname" . | trunc 49 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "orka.containerWorkerServiceAccountName" -}}
{{- printf "%s-container-worker" (include "orka.fullname" . | trunc 46 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Read the live controller's exact namespace watch scope. */}}
{{- define "orka.existingControllerWatchNamespace" -}}
{{- $watchNamespaces := list -}}
{{- range (dig "spec" "template" "spec" "containers" (list) .) -}}
{{- if eq (default "" .name) "controller" -}}
{{- range (default (list) .args) -}}
{{- $arg := toString . -}}
{{- if hasPrefix "--watch-namespace=" $arg -}}
{{- $watchNamespaces = append $watchNamespaces (trimPrefix "--watch-namespace=" $arg) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if eq (len $watchNamespaces) 1 -}}
{{- index $watchNamespaces 0 -}}
{{- end -}}
{{- end }}

{{/* Read the exact chart fullname from the live controller's in-cluster URL:
<fullname>.<namespace>.svc, optionally followed by the cluster domain, which
earlier releases omitted. */}}
{{- define "orka.existingControllerFullname" -}}
{{- $fullnames := list -}}
{{- $namespaceSuffix := printf ".%s.svc" .namespace -}}
{{- range (dig "spec" "template" "spec" "containers" (list) .controller) -}}
{{- if eq (default "" .name) "controller" -}}
{{- range (default (list) .args) -}}
{{- $arg := toString . -}}
{{- if hasPrefix "--controller-url=http://" $arg -}}
{{- $endpoint := trimPrefix "--controller-url=http://" $arg -}}
{{- $hostPort := first (splitList "/" $endpoint) -}}
{{- $host := first (splitList ":" $hostPort) -}}
{{- /* Split only at the first suffix: the cluster domain may repeat it. */ -}}
{{- $parts := splitn $namespaceSuffix 2 $host -}}
{{- if eq (len $parts) 2 -}}
{{- $fullname := $parts._0 -}}
{{- $clusterDomain := $parts._1 -}}
{{- if and $fullname (not (contains "." $fullname)) (or (eq $clusterDomain "") (and (hasPrefix "." $clusterDomain) (gt (len $clusterDomain) 1))) -}}
{{- $fullnames = append $fullnames $fullname -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if eq (len $fullnames) 1 -}}
{{- index $fullnames 0 -}}
{{- end -}}
{{- end }}

{{/* Read the live controller's exact ACP runtime namespace. */}}
{{- define "orka.existingControllerACPRuntimeNamespace" -}}
{{- $runtimeNamespaces := list -}}
{{- range (dig "spec" "template" "spec" "containers" (list) .) -}}
{{- if eq (default "" .name) "controller" -}}
{{- range (default (list) .args) -}}
{{- $arg := toString . -}}
{{- if hasPrefix "--acp-runtime-namespace=" $arg -}}
{{- $runtimeNamespaces = append $runtimeNamespaces (trimPrefix "--acp-runtime-namespace=" $arg) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if eq (len $runtimeNamespaces) 1 -}}
{{- index $runtimeNamespaces 0 -}}
{{- end -}}
{{- end }}

{{/* Read the live controller's exact protocol identity. */}}
{{- define "orka.existingControllerMode" -}}
{{- $modes := list -}}
{{- range (dig "spec" "template" "spec" "containers" (list) .) -}}
{{- if eq (default "" .name) "controller" -}}
{{- range (default (list) .args) -}}
{{- $arg := toString . -}}
{{- if hasPrefix "--controller-mode=" $arg -}}
{{- $modes = append $modes (trimPrefix "--controller-mode=" $arg) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if eq (len $modes) 1 -}}
{{- $mode := index $modes 0 -}}
{{- $mode -}}
{{- end -}}
{{- end }}

{{/* Read the live controller's exact agent-execution snapshot Secret name. */}}
{{- define "orka.existingControllerAgentExecutionSnapshotSecretName" -}}
{{- $volumes := list -}}
{{- range (dig "spec" "template" "spec" "volumes" (list) .) -}}
{{- if eq (default "" .name) "agent-execution-snapshot-key" -}}
{{- $volumes = append $volumes . -}}
{{- end -}}
{{- end -}}
{{- if eq (len $volumes) 1 -}}
{{- dig "secret" "secretName" "" (index $volumes 0) -}}
{{- end -}}
{{- end }}

{{/* Read the live controller's exact snapshot Secret item mounted as key. */}}
{{- define "orka.existingControllerAgentExecutionSnapshotSecretKey" -}}
{{- $volumes := list -}}
{{- range (dig "spec" "template" "spec" "volumes" (list) .) -}}
{{- if eq (default "" .name) "agent-execution-snapshot-key" -}}
{{- $volumes = append $volumes . -}}
{{- end -}}
{{- end -}}
{{- if eq (len $volumes) 1 -}}
{{- $keys := list -}}
{{- range (dig "secret" "items" (list) (index $volumes 0)) -}}
{{- if eq (default "" .path) "key" -}}
{{- $keys = append $keys (default "" .key) -}}
{{- end -}}
{{- end -}}
{{- if eq (len $keys) 1 -}}
{{- index $keys 0 -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- define "orka.controllerName" -}}
{{- printf "%s-controller" (include "orka.fullname" . | trunc 52 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "orka.controllerWebhookServiceName" -}}
{{- printf "%s-webhook" (include "orka.fullname" . | trunc 55 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Keep legacy short names, but hash any identity controllerName truncates. */}}
{{- define "orka.controllerWebhookName" -}}
{{- $fullname := include "orka.fullname" . -}}
{{- if le (len $fullname) 52 -}}
{{- include "orka.controllerName" . -}}
{{- else -}}
{{- $identity := printf "%s/%s/%s/%s/%s" .Release.Namespace .Release.Name (default "" .Values.fullnameOverride) (default "" .Values.nameOverride) .Chart.Name -}}
{{- printf "%s-controller-%s" ($fullname | trunc 39 | trimSuffix "-") (sha256sum $identity | trunc 12) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end }}

{{- define "orka.controllerClusterRoleName" -}}
{{- printf "%s-cluster" (include "orka.controllerWebhookName" .) -}}
{{- end }}

{{- define "orka.controllerUsername" -}}
{{- printf "system:serviceaccount:%s:%s" .Release.Namespace (include "orka.serviceAccountName" .) -}}
{{- end }}

{{- define "orka.publisherName" -}}
{{- printf "%s-workspace-publisher" (include "orka.fullname" . | trunc 43 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "orka.publisherAuthSecretName" -}}
{{- printf "%s-workspace-publisher-auth" (include "orka.fullname" . | trunc 38 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
The publisher bearer is transmitted on every request; the operation-capability
secret is a signing key that must never transit. Sharing keys or values would
let a bearer holder mint valid operation capabilities.
*/}}
{{- define "orka.validatePublisherAuth" -}}
{{- if .Values.publisher.enabled -}}
{{- if eq (trim .Values.publisher.auth.controllerTokenKey) (trim .Values.publisher.auth.capabilitySecretKey) -}}
{{- fail "publisher.auth.controllerTokenKey and publisher.auth.capabilitySecretKey must reference distinct Secret keys" -}}
{{- end -}}
{{- if and .Values.publisher.auth.controllerToken (eq .Values.publisher.auth.controllerToken .Values.publisher.auth.capabilitySecret) -}}
{{- fail "publisher.auth.controllerToken and publisher.auth.capabilitySecret must be distinct values" -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- define "orka.acpArtifactSecretName" -}}
{{- printf "%s-acp-artifact-capability" (include "orka.fullname" . | trunc 39 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "orka.providerProxyName" -}}
{{- printf "%s-provider-auth-proxy" (include "orka.fullname" . | trunc 43 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "orka.scmEgressProxyName" -}}
{{- printf "%s-scm-egress-proxy" (include "orka.fullname" . | trunc 46 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "orka.scmEgressProxyAuthSecretName" -}}
{{- printf "%s-scm-egress-proxy-auth" (include "orka.fullname" . | trunc 41 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "orka.storeName" -}}
{{- printf "%s-store" (include "orka.fullname" . | trunc 57 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create the name of the workspace publisher ServiceAccount to use.
*/}}
{{- define "orka.publisherServiceAccountName" -}}
{{- if .Values.publisher.serviceAccount.create }}
{{- default (include "orka.publisherName" .) .Values.publisher.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.publisher.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Require an explicit tag or SHA256 digest for configured ACP runtime images.
The controller resolves tags before admitting runtime workloads.
An empty provider image leaves that provider unavailable; Tasks still fail closed
because the ACP runtime remains enabled and has no legacy fallback.
*/}}
{{- define "orka.validateACPRuntimeImage" -}}
{{- $name := .name -}}
{{- $ref := default "" .ref -}}
{{- if $ref -}}
{{/* Match the canonical names accepted by the controller's distribution/reference parser. */}}
{{- $domainComponent := `[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?` -}}
{{- $domain := printf `(?:%s(?:\.%s)*|\[[a-fA-F0-9:]+\])(?::[0-9]+)?` $domainComponent $domainComponent -}}
{{- $pathComponent := `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*` -}}
{{- $path := printf `%s(?:/%s)*` $pathComponent $pathComponent -}}
{{- $tag := `[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}` -}}
{{- $suffix := printf `(?::%s(?:@sha256:[0-9a-f]{64})?|@sha256:[0-9a-f]{64})` $tag -}}
{{- $error := printf "%s must use a full registry/repository name with an explicit tag or SHA256 digest" $name -}}
{{- if not (regexMatch (printf `^(?:%s/)?%s%s$` $domain $path $suffix) $ref) -}}
{{- fail $error -}}
{{- end -}}
{{- $imageName := regexReplaceAll (printf `%s$` $suffix) $ref "" -}}
{{- $parts := splitList "/" $imageName -}}
{{- if lt (len $parts) 2 -}}
{{- fail $error -}}
{{- end -}}
{{- $registry := first $parts -}}
{{- $repository := join "/" (rest $parts) -}}
{{/* The parser treats a prefix outside its domain grammar as part of the repository path. */}}
{{- if not (regexMatch (printf `^%s$` $domain) $registry) -}}
{{- $repository = $imageName -}}
{{- end -}}
{{- $qualified := or (eq $registry "localhost") (contains "." $registry) (contains ":" $registry) (ne (lower $registry) $registry) -}}
{{- if or (not $qualified) (eq $registry "index.docker.io") (and (eq $registry "docker.io") (not (contains "/" $repository))) (gt (len $repository) 255) -}}
{{- fail $error -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
The chart-managed provider proxy stays in the release namespace. Operators
choose its upstream gateway and explicitly allow the required network access.
*/}}
{{- define "orka.validateProviderProxyConfig" -}}
{{- if .Values.providerProxy.enabled -}}
{{- $configuredNamespace := trim (default "" .Values.controller.acpRuntime.providerProxyNamespace) -}}
{{- if and $configuredNamespace (ne $configuredNamespace .Release.Namespace) -}}
{{- fail (printf "controller.acpRuntime.providerProxyNamespace must be empty or match the Helm release namespace %q when providerProxy.enabled=true" .Release.Namespace) -}}
{{- end -}}
{{- $upstream := trimSuffix "/" (trim (default "" .Values.providerProxy.upstreamBaseURL)) -}}
{{- if not (regexMatch `^https?://(\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*\]|[A-Za-z0-9][^/?#@\[\]:[:space:]]*)(:[0-9]+)?(/[^?#[:space:]]*)?$` $upstream) -}}
{{- fail "providerProxy.upstreamBaseURL must be an HTTP(S) URL without credentials, a query, or a fragment when providerProxy.enabled=true" -}}
{{- end -}}
{{- $upstreamURL := urlParse $upstream -}}
{{- $port := trimPrefix ":" (regexFind `:[0-9]+$` $upstreamURL.host) -}}
{{- if and $port (or (lt (atoi $port) 1) (gt (atoi $port) 65535)) -}}
{{- fail "providerProxy.upstreamBaseURL port must be between 1 and 65535" -}}
{{- end -}}
{{/* Match the proxy's url.Parse followed by HasUnsafePathSegment, including its second path decode. */}}
{{- $path := $upstreamURL.path -}}
{{- range $pass := until 2 -}}
{{- if regexMatch `(^|/)\.{1,2}(/|$)|\\|\x00` $path -}}
{{- fail "providerProxy.upstreamBaseURL path must not contain dot segments, backslashes, or null bytes, including encoded forms" -}}
{{- end -}}
{{- if eq $pass 0 -}}
{{/* Escape delimiters and controls, but retain percent escapes for one more path decode. */}}
{{- $decodeURL := printf "/%s" ($path | urlquery | replace "+" "%20" | replace "%25" "%") -}}
{{- $path = (urlParse $decodeURL).path -}}
{{- end -}}
{{- end -}}
{{- if not (kindIs "slice" .Values.providerProxy.egress) -}}
{{- fail "providerProxy.egress must be a list of NetworkPolicy egress rules" -}}
{{- end -}}
{{- if empty .Values.providerProxy.egress -}}
{{- $service := include "orka.providerProxyUpstreamService" . | fromJson -}}
{{- if not $service.name -}}
{{- fail "providerProxy.egress is required unless providerProxy.upstreamBaseURL names an in-cluster Service as http(s)://<service>.<namespace>.svc[:port]; the chart then derives the egress rule from that Service" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
The controller uses a process-local SQLite store, so production deployments
must have exactly one elected writer and must not overlap Pods during rollout.
*/}}
{{- define "orka.validateSQLiteController" -}}
{{- if ne (int .Values.controller.replicas) 1 -}}
{{- fail "controller.replicas must be exactly 1 when using the SQLite store backend" -}}
{{- end -}}
{{- if not .Values.controller.leaderElect -}}
{{- fail "controller.leaderElect must be true when using the SQLite store backend" -}}
{{- end -}}
{{- end }}

{{/*
Storage bindings. Each contract is served by embedded SQLite ("sqlite") or by
an adapter named under storage.adapters. A missing storage block, as left by
helm upgrade --reuse-values from an older chart, binds both contracts to
SQLite. orka.storageBindings validates the shape of the storage block and
returns the resolved bindings as JSON. Only a missing or null value takes a
default; any other value of the wrong type fails, so it cannot silently leave
a contract on SQLite.
*/}}
{{- define "orka.storageBindings" -}}
{{- $storage := .Values.storage -}}
{{- if kindIs "invalid" $storage -}}
{{- $storage = dict -}}
{{- end -}}
{{- if not (kindIs "map" $storage) -}}
{{- fail "storage must be a map with bindings and adapters" -}}
{{- end -}}
{{- range $key, $_ := $storage -}}
{{- if not (has $key (list "bindings" "adapters" "experimental")) -}}
{{- fail (printf "storage.%s is not a storage setting; use storage.bindings, storage.adapters and storage.experimental" $key) -}}
{{- end -}}
{{- end -}}
{{- $experimental := $storage.experimental -}}
{{- if not (or (kindIs "invalid" $experimental) (kindIs "map" $experimental)) -}}
{{- fail "storage.experimental must be a map" -}}
{{- end -}}
{{- range $key, $value := ($experimental | default dict) -}}
{{- if ne $key "allowPartialWire" -}}
{{- fail (printf "storage.experimental.%s is not a storage setting; use storage.experimental.allowPartialWire" $key) -}}
{{- end -}}
{{- if not (kindIs "bool" $value) -}}
{{- fail "storage.experimental.allowPartialWire must be true or false" -}}
{{- end -}}
{{- end -}}
{{- $adapters := $storage.adapters -}}
{{- if not (or (kindIs "invalid" $adapters) (kindIs "map" $adapters)) -}}
{{- fail "storage.adapters must be a map of adapter names to adapter settings" -}}
{{- end -}}
{{- $bindings := $storage.bindings -}}
{{- if kindIs "invalid" $bindings -}}
{{- $bindings = dict -}}
{{- end -}}
{{- if not (kindIs "map" $bindings) -}}
{{- fail "storage.bindings must be a map with state and artifacts" -}}
{{- end -}}
{{- /* A misspelled contract must fail rather than leave that contract on SQLite. */ -}}
{{- range $key, $_ := $bindings -}}
{{- if not (has $key (list "state" "artifacts")) -}}
{{- fail (printf "storage.bindings.%s is not a storage contract; use state or artifacts" $key) -}}
{{- end -}}
{{- end -}}
{{- $resolved := dict -}}
{{- range $contract := list "state" "artifacts" -}}
{{- $backend := "sqlite" -}}
{{- if hasKey $bindings $contract -}}
{{- $backend = get $bindings $contract -}}
{{- end -}}
{{- if or (not (kindIs "string" $backend)) (empty $backend) -}}
{{- fail (printf "storage.bindings.%s must be \"sqlite\" or the name of an adapter in storage.adapters" $contract) -}}
{{- end -}}
{{- $_ := set $resolved $contract $backend -}}
{{- end -}}
{{- $resolved | toJson -}}
{{- end }}

{{/*
Non-empty when the controller needs a storage configuration file: a contract
is bound to an adapter, or adapters are configured. With both contracts on
SQLite and no adapters, the controller keeps its default flags.
*/}}
{{- define "orka.storageConfigEnabled" -}}
{{- $bindings := include "orka.storageBindings" . | fromJson -}}
{{- $storage := .Values.storage | default dict -}}
{{- if or (ne $bindings.state "sqlite") (ne $bindings.artifacts "sqlite") (not (empty $storage.adapters)) -}}
true
{{- end -}}
{{- end }}

{{/*
Non-empty when a contract is bound to embedded SQLite.
*/}}
{{- define "orka.storageUsesSQLite" -}}
{{- $bindings := include "orka.storageBindings" . | fromJson -}}
{{- if or (eq $bindings.state "sqlite") (eq $bindings.artifacts "sqlite") -}}
true
{{- end -}}
{{- end }}

{{/*
Chart-side checks that give early feedback; the controller validates every
field again when it loads the file.
*/}}
{{- define "orka.validateStorage" -}}
{{- $bindings := include "orka.storageBindings" . | fromJson -}}
{{- $storage := .Values.storage | default dict -}}
{{- $adapters := $storage.adapters | default dict -}}
{{- range $contract := list "state" "artifacts" -}}
{{- $backend := get $bindings $contract -}}
{{- if and (ne $backend "sqlite") (not (hasKey $adapters $backend)) -}}
{{- fail (printf "storage.bindings.%s names %q, which is not in storage.adapters" $contract $backend) -}}
{{- end -}}
{{- end -}}
{{- range $name := keys $adapters | sortAlpha -}}
{{- if eq $name "sqlite" -}}
{{- fail "storage.adapters.sqlite is reserved for embedded SQLite; choose another adapter name" -}}
{{- end -}}
{{- if and (ne $bindings.state $name) (ne $bindings.artifacts $name) -}}
{{- fail (printf "storage.adapters.%s is not bound to any contract in storage.bindings" $name) -}}
{{- end -}}
{{- end -}}
{{- $_ := include "orka.storageServiceAccountTokens" . -}}
{{- end }}

{{/*
The client authentication of one storage adapter, given as a dict with name
and adapter. It fails unless the adapter sets exactly one of
clientAuth.bearerTokenSecretRef and clientAuth.serviceAccountToken. For a
ServiceAccount token it returns JSON with the resolved audience (default
orka.ai/storage/<name>), expirationSeconds (default 3600) and tokenPath, the
file the controller Deployment projects the token to; otherwise nothing. An
adapter that is not a map is left to the controller to reject.
*/}}
{{- define "orka.storageAdapterServiceAccountToken" -}}
{{- $name := .name -}}
{{- $adapter := .adapter -}}
{{- $prefix := printf "storage.adapters.%s.clientAuth" $name -}}
{{- if kindIs "map" $adapter -}}
{{- $clientAuth := $adapter.clientAuth -}}
{{- if kindIs "invalid" $clientAuth -}}
{{- $clientAuth = dict -}}
{{- end -}}
{{- if not (kindIs "map" $clientAuth) -}}
{{- fail (printf "%s must be a map with bearerTokenSecretRef or serviceAccountToken" $prefix) -}}
{{- end -}}
{{- $hasBearer := not (kindIs "invalid" $clientAuth.bearerTokenSecretRef) -}}
{{- $token := $clientAuth.serviceAccountToken -}}
{{- $hasToken := not (kindIs "invalid" $token) -}}
{{- if and $hasBearer $hasToken -}}
{{- fail (printf "%s sets both bearerTokenSecretRef and serviceAccountToken; set exactly one" $prefix) -}}
{{- end -}}
{{- if not (or $hasBearer $hasToken) -}}
{{- fail (printf "%s must set serviceAccountToken for an adapter in the cluster (serviceRef) or bearerTokenSecretRef" $prefix) -}}
{{- end -}}
{{- if $hasToken -}}
{{- if not (kindIs "map" $token) -}}
{{- fail (printf "%s.serviceAccountToken must be a map with optional audience and expirationSeconds; use {} for the defaults" $prefix) -}}
{{- end -}}
{{- range $key, $_ := $token -}}
{{- if eq $key "tokenPath" -}}
{{- fail (printf "%s.serviceAccountToken.tokenPath is set by the chart, which projects the token to /var/run/secrets/orka.ai/storage/%s/token" $prefix $name) -}}
{{- end -}}
{{- if not (has $key (list "audience" "expirationSeconds")) -}}
{{- fail (printf "%s.serviceAccountToken.%s is not a setting; use audience and expirationSeconds" $prefix $key) -}}
{{- end -}}
{{- end -}}
{{- if kindIs "invalid" $adapter.serviceRef -}}
{{- fail (printf "%s.serviceAccountToken requires serviceRef: a cluster ServiceAccount token is never sent to a url; use bearerTokenSecretRef for an adapter outside the cluster" $prefix) -}}
{{- end -}}
{{- /* The name becomes a path in the projected volume. */ -}}
{{- if or (gt (len $name) 63) (not (regexMatch `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` $name)) -}}
{{- fail (printf "storage.adapters.%s must be a lowercase DNS label of at most 63 characters to use serviceAccountToken" $name) -}}
{{- end -}}
{{- $audience := printf "orka.ai/storage/%s" $name -}}
{{- if kindIs "string" $token.audience -}}
{{- if ne $token.audience "" -}}
{{- $audience = $token.audience -}}
{{- end -}}
{{- else if not (kindIs "invalid" $token.audience) -}}
{{- fail (printf "%s.serviceAccountToken.audience must be a string" $prefix) -}}
{{- end -}}
{{- if or (gt (len $audience) 253) (not (regexMatch `^[A-Za-z0-9][A-Za-z0-9._~:/@+=-]*$` $audience)) -}}
{{- fail (printf "%s.serviceAccountToken.audience must be at most 253 characters, start with a letter or digit and contain only letters, digits and . _ ~ : / @ + = -" $prefix) -}}
{{- end -}}
{{- $seconds := 3600 -}}
{{- $value := $token.expirationSeconds -}}
{{- if not (kindIs "invalid" $value) -}}
{{- if not (or (kindIs "int" $value) (kindIs "int64" $value) (kindIs "float64" $value)) -}}
{{- fail (printf "%s.serviceAccountToken.expirationSeconds must be an integer from 600 to 4294967296" $prefix) -}}
{{- end -}}
{{- /* Zero selects the default, as it does in the controller. */ -}}
{{- if ne (float64 $value) 0.0 -}}
{{- if or (ne (float64 $value) (floor $value)) (lt (float64 $value) 600.0) (gt (float64 $value) 4294967296.0) -}}
{{- fail (printf "%s.serviceAccountToken.expirationSeconds must be an integer from 600 to 4294967296" $prefix) -}}
{{- end -}}
{{- $seconds = int64 $value -}}
{{- end -}}
{{- end -}}
{{- dict "audience" $audience "expirationSeconds" $seconds "tokenPath" (printf "/var/run/secrets/orka.ai/storage/%s/token" $name) | toJson -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
The ServiceAccount tokens of all storage adapters that use one, as a JSON
map from adapter name to the settings orka.storageAdapterServiceAccountToken
resolves. Each adapter needs its own audience, so one adapter cannot replay
the controller's token to another.
*/}}
{{- define "orka.storageServiceAccountTokens" -}}
{{- $storage := .Values.storage | default dict -}}
{{- $adapters := $storage.adapters | default dict -}}
{{- $tokens := dict -}}
{{- $audiences := dict -}}
{{- range $name := keys $adapters | sortAlpha -}}
{{- $resolved := include "orka.storageAdapterServiceAccountToken" (dict "name" $name "adapter" (get $adapters $name)) -}}
{{- if $resolved -}}
{{- $token := $resolved | fromJson -}}
{{- if hasKey $audiences $token.audience -}}
{{- fail (printf "storage.adapters.%s.clientAuth.serviceAccountToken.audience %q is also the audience of storage.adapters.%s; each adapter needs its own" $name $token.audience (get $audiences $token.audience)) -}}
{{- end -}}
{{- $_ := set $audiences $token.audience $name -}}
{{- $_ := set $tokens $name $token -}}
{{- end -}}
{{- end -}}
{{- $tokens | toJson -}}
{{- end }}

{{/*
The storage configuration file the controller reads with --storage-config.
It holds bindings, Secret references and token file paths, never Secret or
token values.
*/}}
{{- define "orka.storageConfig" -}}
{{- include "orka.validateStorage" . -}}
{{- $bindings := include "orka.storageBindings" . | fromJson -}}
{{- $storage := .Values.storage | default dict -}}
{{- $config := dict "bindings" $bindings -}}
{{- with $storage.adapters -}}
{{- $adapters := deepCopy . -}}
{{- range $name, $token := include "orka.storageServiceAccountTokens" $ | fromJson -}}
{{- $_ := set (get $adapters $name).clientAuth "serviceAccountToken" $token -}}
{{- end -}}
{{- $_ := set $config "adapters" $adapters -}}
{{- end -}}
{{- toYaml $config -}}
{{- end }}

{{- define "orka.storageConfigName" -}}
{{- printf "%s-storage" (include "orka.fullname" . | trunc 55 | trimSuffix "-") | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Default the tenant namespace to the Helm release namespace.
*/}}
{{- define "orka.watchNamespace" -}}
{{- default .Release.Namespace .Values.controller.watchNamespace -}}
{{- end }}

{{/*
Every release owns the harness-v2 execution contract and one tenant namespace.
controller.mode alone selects the protocol. Leftover harnessV1 values are inert:
helm upgrade --reuse-values carries an older chart's defaults, including them.
*/}}
{{- define "orka.validateControllerMode" -}}
{{- $watchNamespace := include "orka.watchNamespace" . -}}
{{- if ne .Values.controller.mode "harness-v2" -}}
{{- fail "controller.mode must be harness-v2; other harness protocols are unsupported" -}}
{{- end -}}
{{- if ne $watchNamespace .Release.Namespace -}}
{{- fail (printf "controller.watchNamespace must equal the Helm release namespace %q" .Release.Namespace) -}}
{{- end -}}
{{- if not .Values.controller.leaderElect -}}
{{- fail "controller.leaderElect must be true for an isolated controller installation" -}}
{{- end -}}
{{- if .Release.IsUpgrade -}}
{{- $existingNamespace := lookup "v1" "Namespace" "" .Release.Namespace -}}
{{- $existingNamespaceMode := "" -}}
{{- if $existingNamespace -}}
{{- $existingNamespaceMode = dig "metadata" "labels" "orka.ai/controller-mode" "" $existingNamespace -}}
{{- end -}}
{{- if ne $existingNamespaceMode .Values.controller.mode -}}
{{- fail (printf "controller mode identity is missing or incompatible; namespace %q must already claim orka.ai/controller-mode=%s before this release can be upgraded" .Release.Namespace .Values.controller.mode) -}}
{{- end -}}
{{- $root := . -}}
{{- $existingControllerList := lookup "apps/v1" "Deployment" .Release.Namespace "" -}}
{{- $existingControllers := list -}}
{{- range (dig "items" (list) (default (dict) $existingControllerList)) -}}
{{- $labels := dig "metadata" "labels" (dict) . -}}
{{- if and (eq (get $labels "app.kubernetes.io/instance") $root.Release.Name) (eq (get $labels "app.kubernetes.io/component") "controller") (eq (get $labels "app.kubernetes.io/managed-by") $root.Release.Service) -}}
{{- $existingControllers = append $existingControllers . -}}
{{- end -}}
{{- end -}}
{{- if gt (len $existingControllers) 1 -}}
{{- fail (printf "multiple controller Deployments are owned by Helm release %q in namespace %q; restore a single controller before upgrading" .Release.Name .Release.Namespace) -}}
{{- end -}}
{{- $existingController := dict -}}
{{- if eq (len $existingControllers) 1 -}}
{{- $existingController = index $existingControllers 0 -}}
{{- end -}}
{{- if $existingController -}}
{{- $existingWatchNamespace := include "orka.existingControllerWatchNamespace" $existingController | trim -}}
{{- if ne $existingWatchNamespace $watchNamespace -}}
{{- fail (printf "controller.watchNamespace is immutable; the existing controller must already watch namespace %q; install cluster-wide or differently scoped controllers as a new release and namespace" $watchNamespace) -}}
{{- end -}}
{{- $existingMode := include "orka.existingControllerMode" $existingController | trim -}}
{{- if ne $existingMode "harness-v2" -}}
{{- fail "existing controller must explicitly use harness-v2; install unsupported or unclassified controllers as a new release and namespace" -}}
{{- end -}}
{{- $existingSnapshotSecret := include "orka.existingControllerAgentExecutionSnapshotSecretName" $existingController | trim -}}
{{- if not $existingSnapshotSecret -}}
{{- fail "cannot determine the existing agent execution snapshot Secret name from the live controller; restore its exact agent-execution-snapshot-key volume before upgrading" -}}
{{- end -}}
{{- $desiredSnapshotSecret := include "orka.agentExecutionSnapshotSecretName" . -}}
{{- if ne $existingSnapshotSecret $desiredSnapshotSecret -}}
{{- fail (printf "controller.agentExecutionSnapshot.existingSecret is immutable for in-place upgrades; preserve %q so retained encrypted execution snapshots remain decryptable" $existingSnapshotSecret) -}}
{{- end -}}
{{- $existingSnapshotKey := include "orka.existingControllerAgentExecutionSnapshotSecretKey" $existingController | trim -}}
{{- if not $existingSnapshotKey -}}
{{- fail "cannot determine the existing agent execution snapshot Secret key from the live controller; restore its exact item mounted at path key before upgrading" -}}
{{- end -}}
{{- $desiredSnapshotKey := include "orka.agentExecutionSnapshotSecretKey" . -}}
{{- if ne $existingSnapshotKey $desiredSnapshotKey -}}
{{- fail (printf "controller.agentExecutionSnapshot.key is immutable for in-place upgrades; preserve %q so retained encrypted execution snapshots remain decryptable" $existingSnapshotKey) -}}
{{- end -}}

{{- $existingFullname := include "orka.existingControllerFullname" (dict "controller" $existingController "namespace" .Release.Namespace) | trim -}}
{{- if not $existingFullname -}}
{{- fail "cannot determine the existing harness-v2 chart fullname from the live controller; restore its exact --controller-url argument before upgrading" -}}
{{- end -}}
{{- $desiredFullname := include "orka.fullname" . -}}
{{- if ne $existingFullname $desiredFullname -}}
{{- fail (printf "the effective chart fullname is immutable for harness-v2 upgrades; the existing controller uses %q, but this upgrade would use %q" $existingFullname $desiredFullname) -}}
{{- end -}}
{{- $existingRuntimeNamespace := include "orka.existingControllerACPRuntimeNamespace" $existingController | trim -}}
{{- if not $existingRuntimeNamespace -}}
{{- fail "cannot determine the existing harness-v2 ACP runtime namespace; restore its exact --acp-runtime-namespace argument before upgrading" -}}
{{- end -}}
{{- if ne $existingRuntimeNamespace .Values.controller.acpRuntime.namespace -}}
{{- fail (printf "controller.acpRuntime.namespace is immutable; the existing controller uses namespace %q" $existingRuntimeNamespace) -}}
{{- end -}}

{{- end -}}
{{- end -}}
{{- $clientNamespace := trim (default "" .Values.client.namespace) -}}
{{- if and $clientNamespace (ne $clientNamespace $watchNamespace) -}}
{{- fail "client.namespace must be empty or match controller.watchNamespace" -}}
{{- end -}}

{{- if not (trim (default "" .Values.controller.acpRuntime.namespace)) -}}
{{- fail "controller.acpRuntime.namespace is required when controller.mode=harness-v2" -}}
{{- end -}}
{{- if eq .Values.controller.acpRuntime.namespace .Release.Namespace -}}
{{- fail "controller.acpRuntime.namespace must differ from the release namespace" -}}
{{- end -}}

{{- end }}

{{/*
Agent execution snapshots contain sensitive resolved inputs and are encrypted
with an AES-256 key mounted from a Secret. Operators may supply that Secret
through controller.agentExecutionSnapshot.existingSecret. When it is empty the
chart renders an empty release-owned Secret and the controller mints the key
into it on first start (see agent-execution-snapshot-secret.yaml). Both paths resolve
through these helpers so the Deployment mount and the upgrade identity guard
agree on one name and one item key.
*/}}
{{- define "orka.agentExecutionSnapshotSecretName" -}}
{{- $existing := trim (default "" .Values.controller.agentExecutionSnapshot.existingSecret) -}}
{{- if $existing -}}
{{- $existing -}}
{{- else -}}
{{- printf "%s-agent-execution-snapshot" (include "orka.fullname" . | trunc 38 | trimSuffix "-") | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end }}

{{- define "orka.agentExecutionSnapshotGenerated" -}}
{{- if not (trim (default "" .Values.controller.agentExecutionSnapshot.existingSecret)) -}}true{{- end -}}
{{- end }}

{{- define "orka.agentExecutionSnapshotSecretKey" -}}
{{- default "key" (trim (default "" .Values.controller.agentExecutionSnapshot.key)) -}}
{{- end }}

{{/*
The release-local controller serves its own fail-closed webhooks. Its
certificate and CA trust are always operator-managed.
*/}}
{{- define "orka.validateWebhooks" -}}
{{- if not (trim (default "" .Values.webhooks.tls.certKey)) -}}
{{- fail "webhooks.tls.certKey is required" -}}
{{- end -}}
{{- if not (trim (default "" .Values.webhooks.tls.privateKeyKey)) -}}
{{- fail "webhooks.tls.privateKeyKey is required" -}}
{{- end -}}
{{- if and (not (include "orka.webhookTLSGenerated" .)) (not (trim (default "" .Values.webhooks.caBundle))) (empty .Values.webhooks.caInjectionAnnotations) -}}
{{- fail "webhooks requires a nonempty caBundle or caInjectionAnnotations when webhooks.tls.existingSecret is set" -}}
{{- end -}}
{{- if and (include "orka.webhookTLSGenerated" .) (or (trim (default "" .Values.webhooks.caBundle)) (not (empty .Values.webhooks.caInjectionAnnotations))) -}}
{{- fail "webhooks.caBundle and webhooks.caInjectionAnnotations require webhooks.tls.existingSecret; with controller-managed certificates the controller owns caBundle and an external injector would fight it" -}}
{{- end -}}
{{- if or (lt (int .Values.webhooks.timeoutSeconds) 1) (gt (int .Values.webhooks.timeoutSeconds) 30) -}}
{{- fail "webhooks.timeoutSeconds must be between 1 and 30" -}}
{{- end -}}
{{- end }}

{{/*
Webhook serving TLS. With webhooks.tls.existingSecret the operator owns the
certificate and its CA trust. Without it the chart renders an empty
release-owned Secret and the controller fills it with a self-signed CA and
serving certificate, then injects that CA into the release's
ValidatingWebhookConfiguration (see controller-webhook-tls-secret.yaml).
*/}}
{{- define "orka.webhookTLSGenerated" -}}
{{- if not (trim (default "" .Values.webhooks.tls.existingSecret)) -}}true{{- end -}}
{{- end }}

{{- define "orka.webhookTLSSecretName" -}}
{{- $existing := trim (default "" .Values.webhooks.tls.existingSecret) -}}
{{- if $existing -}}
{{- $existing -}}
{{- else -}}
{{- printf "%s-webhook-tls" (include "orka.fullname" . | trunc 51 | trimSuffix "-") | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end }}

{{- define "orka.providerProxyUpstreamBaseURL" -}}
{{- trimSuffix "/" (trim (default "" .Values.providerProxy.upstreamBaseURL)) -}}
{{- end }}

{{/*
Split providerProxy.upstreamBaseURL into the in-cluster Service it names, as
JSON {name, namespace, port}. Empty name when the host is not of the form
<service>.<namespace>.svc or <service>.<namespace>.svc.cluster.local.
*/}}
{{- define "orka.providerProxyUpstreamService" -}}
{{- $url := urlParse (include "orka.providerProxyUpstreamBaseURL" .) -}}
{{- $hostport := default "" $url.host -}}
{{- $host := regexReplaceAll `:[0-9]+$` $hostport "" -}}
{{- $port := trimPrefix ":" (regexFind `:[0-9]+$` $hostport) -}}
{{- if not $port -}}{{- $port = ternary "443" "80" (eq $url.scheme "https") -}}{{- end -}}
{{- $parts := splitList "." $host -}}
{{- $name := "" -}}
{{- $namespace := "" -}}
{{- if and (ge (len $parts) 3) (eq (index $parts 2) "svc") (or (eq (len $parts) 3) (and (eq (len $parts) 5) (eq (index $parts 3) "cluster") (eq (index $parts 4) "local"))) -}}
{{- $name = index $parts 0 -}}
{{- $namespace = index $parts 1 -}}
{{- end -}}
{{- dict "name" $name "namespace" $namespace "port" $port | toJson -}}
{{- end }}

{{/*
Create the namespace for the chart-managed client ServiceAccount. Static
installations always place the client in the watched namespace.
*/}}
{{- define "orka.clientNamespace" -}}
{{- if .Values.client.namespace }}
{{- .Values.client.namespace }}
{{- else }}
{{- include "orka.watchNamespace" . }}
{{- end }}
{{- end }}

{{/*
Create release-scoped worker ClusterRole names.
*/}}
{{- define "orka.aiWorkerClusterRoleName" -}}
{{- printf "%s-ai-worker-role" (include "orka.fullname" .) | trunc 253 | trimSuffix "-" }}
{{- end }}

{{- define "orka.vendorWorkerClusterRoleName" -}}
{{- printf "%s-vendor-worker-role" (include "orka.fullname" .) | trunc 253 | trimSuffix "-" }}
{{- end }}

{{- define "orka.containerWorkerClusterRoleName" -}}
{{- printf "%s-container-worker-role" (include "orka.fullname" .) | trunc 253 | trimSuffix "-" }}
{{- end }}

{{/*
Create release-scoped static worker RoleBinding names.
*/}}
{{- define "orka.aiWorkerRoleBindingName" -}}
{{- printf "%s-ai-worker-rolebinding" (include "orka.fullname" .) | trunc 253 | trimSuffix "-" }}
{{- end }}

{{- define "orka.vendorWorkerRoleBindingName" -}}
{{- printf "%s-vendor-worker-rolebinding" (include "orka.fullname" .) | trunc 253 | trimSuffix "-" }}
{{- end }}

{{- define "orka.containerWorkerRoleBindingName" -}}
{{- printf "%s-container-worker-rolebinding" (include "orka.fullname" .) | trunc 253 | trimSuffix "-" }}
{{- end }}

{{/* Require an explicit image tag or SHA256 digest. Release preparation supplies tags. */}}
{{- define "orka.imageRef" -}}
{{- $repository := required "image.repository is required" .repository -}}
{{- if .digest -}}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" .digest) -}}
{{- fail "image.digest must be a sha256 digest" -}}
{{- end -}}
{{ printf "%s@%s" $repository .digest }}
{{- else -}}
{{- $tag := required "image.tag is required when image.digest is unset" .tag | toString -}}
{{- if not (regexMatch "^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$" $tag) -}}
{{- fail "image.tag must be a valid container image tag" -}}
{{- end -}}
{{ printf "%s:%s" $repository $tag }}
{{- end -}}
{{- end }}

{{/*
Agent hosts are opt-in. Their Pods, volumes and Secrets
live in a namespace the controller never shares with its watch or ACP runtime
namespaces, and the orka-host-agent sidecar image must be immutable.
*/}}
{{- define "orka.agentHostsEnabled" -}}
{{- if dig "agentHosts" "enabled" false .Values.controller -}}true{{- end -}}
{{- end }}

{{- define "orka.agentHostNamespace" -}}
{{- trim (toString (dig "agentHosts" "namespace" "" .Values.controller)) -}}
{{- end }}

{{/* Match the digest pin required by agenthost.ValidateTemplate. */}}
{{- define "orka.validateAgentHostImage" -}}
{{- if not (regexMatch `^[^@\s]+@sha256:[a-f0-9]{64}$` (toString .ref)) -}}
{{- fail (printf "%s must be pinned by digest: <repository>@sha256:<digest>" .name) -}}
{{- end -}}
{{- end }}

{{- define "orka.agentHostAgentImage" -}}
{{- $image := trim (toString (dig "agentHosts" "agentImage" "" .Values.controller)) -}}
{{- if not $image -}}
{{- if not .Values.controller.image.digest -}}
{{- fail "controller.agentHosts.agentImage must name a digest-pinned image, or controller.image.digest must pin the controller image it defaults to" -}}
{{- end -}}
{{- $image = include "orka.imageRef" .Values.controller.image -}}
{{- end -}}
{{- $_ := include "orka.validateAgentHostImage" (dict "name" "controller.agentHosts.agentImage" "ref" $image) -}}
{{- $image -}}
{{- end }}

{{/* Whether to install the AI worker identity policy. Absent (for example under
--reuse-values from an older release) means enabled. */}}
{{- define "orka.aiWorkerIdentityProtection" -}}
{{- $value := dig "ai" "identityProtection" true .Values.workers -}}
{{- if not (kindIs "bool" $value) -}}
{{- fail "workers.ai.identityProtection must be true or false" -}}
{{- end -}}
{{- if $value }}true{{ end -}}
{{- end }}

{{/* Secret holding the Ed25519 keys that sign Task webhook deliveries. */}}
{{- define "orka.taskWebhookSigningSecretName" -}}
{{- default (printf "%s-task-webhook-signing" (include "orka.fullname" .)) (trim (toString (dig "taskWebhooks" "signingSecretName" "" .Values.controller))) -}}
{{- end }}

{{/*
Namespace holding only the Task webhook signing Secret. Task and Agent
secretRefs mount any Secret in the Task namespace and worker roles are bound
there, so the key must live where no Task, runtime or agent host runs. The
default is derived from the release namespace so that each release owns its
own signing namespace.
*/}}
{{- define "orka.taskWebhookSigningNamespace" -}}
{{- $namespace := trim (toString (dig "taskWebhooks" "signingNamespace" "" .Values.controller)) -}}
{{- if not $namespace -}}
{{- $namespace = printf "%s-task-webhook-signing" .Release.Namespace -}}
{{- if gt (len $namespace) 63 -}}
{{- $namespace = printf "%s-%s-task-webhook-signing" (.Release.Namespace | trunc 30 | trimSuffix "-") (sha256sum .Release.Namespace | trunc 8) -}}
{{- end -}}
{{- end -}}
{{- $namespace -}}
{{- end }}

{{- define "orka.validateTaskWebhooks" -}}
{{- $secret := include "orka.taskWebhookSigningSecretName" . -}}
{{- if or (gt (len $secret) 253) (not (regexMatch `^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$` $secret)) -}}
{{- fail (printf "controller.taskWebhooks.signingSecretName %q must be a Secret name" $secret) -}}
{{- end -}}
{{- $namespace := include "orka.taskWebhookSigningNamespace" . -}}
{{- if or (gt (len $namespace) 63) (not (regexMatch `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` $namespace)) -}}
{{- fail (printf "controller.taskWebhooks.signingNamespace %q must be a DNS-1123 label, as a namespace name is" $namespace) -}}
{{- end -}}
{{- $reserved := list .Release.Namespace (include "orka.watchNamespace" .) (include "orka.clientNamespace" .) .Values.controller.acpRuntime.namespace (include "orka.agentHostNamespace" .) -}}
{{- if has $namespace $reserved -}}
{{- fail (printf "controller.taskWebhooks.signingNamespace %q must differ from the Helm release, client, ACP runtime and agent-host namespaces: Tasks there can mount its Secrets" $namespace) -}}
{{- end -}}
{{- end }}

{{- define "orka.validateAgentHosts" -}}
{{- if include "orka.agentHostsEnabled" . -}}
{{- $namespace := include "orka.agentHostNamespace" . -}}
{{- if not $namespace -}}
{{- fail "controller.agentHosts.namespace is required when controller.agentHosts.enabled=true" -}}
{{- end -}}
{{- if or (gt (len $namespace) 63) (not (regexMatch `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` $namespace)) -}}
{{- fail (printf "controller.agentHosts.namespace %q must be a DNS-1123 label, as a namespace name is" $namespace) -}}
{{- end -}}
{{- if or (eq $namespace .Release.Namespace) (eq $namespace .Values.controller.acpRuntime.namespace) -}}
{{- fail (printf "controller.agentHosts.namespace %q must differ from the Helm release namespace and controller.acpRuntime.namespace" $namespace) -}}
{{- end -}}
{{- $_ := include "orka.agentHostAgentImage" . -}}
{{- end -}}
{{- if include "orka.agentHostGitHubEnabled" . -}}
{{- $github := include "orka.agentHostGitHub" . | fromYaml -}}
{{- if not (include "orka.agentHostsEnabled" .) -}}
{{- fail "controller.agentHosts.github.enabled requires controller.agentHosts.enabled=true" -}}
{{- end -}}
{{- if not (dig "connectors" "enabled" false .Values.controller) -}}
{{- fail "controller.agentHosts.github.enabled requires controller.connectors.enabled=true: hosts are fed by people's GitHub links" -}}
{{- end -}}
{{- if not (trim (toString $github.clientID)) -}}
{{- fail "controller.agentHosts.github.clientID is required: the GitHub App's client ID" -}}
{{- end -}}
{{- if eq (empty $github.clientSecret.existingSecret) (empty $github.clientSecret.value) -}}
{{- fail "set exactly one of controller.agentHosts.github.clientSecret.existingSecret and .value" -}}
{{- end -}}
{{- $secret := toString $github.clientSecret.existingSecret -}}
{{- if and $secret (not (regexMatch `^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$` $secret)) -}}
{{- fail "controller.agentHosts.github.clientSecret.existingSecret must be a Secret name" -}}
{{- end -}}
{{- if not (regexMatch `^[-._a-zA-Z0-9]{1,253}$` (toString $github.clientSecret.key)) -}}
{{- fail "controller.agentHosts.github.clientSecret.key must be a Secret data key" -}}
{{- end -}}
{{- if not (regexMatch `^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$` (toString $github.providerName)) -}}
{{- fail "controller.agentHosts.github.providerName must be a lowercase name of at most 63 characters" -}}
{{- end -}}
{{- end -}}
{{- /* Without agent hosts the controller stops reconciling AgentHosts: their
Pods keep running and their deletion never finishes. The CRD is checked
first, so an upgrade from a release without it does not fail on the kind. */ -}}
{{- if and .Release.IsUpgrade (not (include "orka.agentHostsEnabled" .)) -}}
{{- if lookup "apiextensions.k8s.io/v1" "CustomResourceDefinition" "" "agenthosts.core.orka.ai" -}}
{{- $hosts := dig "items" list (lookup "core.orka.ai/v1alpha1" "AgentHost" .Release.Namespace "") -}}
{{- if $hosts -}}
{{- fail (printf "controller.agentHosts.enabled=false would leave %d AgentHost(s) in %s that nothing stops or cleans up; delete them, wait until they are gone, then upgrade" (len $hosts) .Release.Namespace) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- define "orka.githubSignInEnabled" -}}
{{- if dig "githubSignIn" "enabled" false .Values.controller -}}
{{- if not (include "orka.agentHostGitHubEnabled" .) -}}
{{- fail "controller.githubSignIn.enabled requires controller.agentHosts.github: sign-in uses the agent-host GitHub App" -}}
{{- end -}}
{{- if not (or (dig "githubSignIn" "allowedOrgs" list .Values.controller) (dig "githubSignIn" "allowedTeams" list .Values.controller)) -}}
{{- fail "controller.githubSignIn needs allowedOrgs or allowedTeams: only their active members may sign in" -}}
{{- end -}}
true
{{- end -}}
{{- end }}

{{- define "orka.agentHostGitHubEnabled" -}}
{{- if dig "agentHosts" "github" "enabled" false .Values.controller -}}true{{- end -}}
{{- end }}

{{- define "orka.agentHostGitHubSecretName" -}}
{{- $github := include "orka.agentHostGitHub" . | fromYaml -}}
{{- default (printf "%s-github-app" (include "orka.fullname" .)) $github.clientSecret.existingSecret -}}
{{- end }}

{{/*
The agent-host GitHub settings and template with the chart's defaults under
them: an upgrade that reuses an older release's values has none of these
maps, and must render as a fresh install would. The defaults match values.yaml.
*/}}
{{- define "orka.agentHostGitHub" -}}
{{- $defaults := dict "providerName" "github" "displayName" "GitHub" "clientID" "" "clientSecret" (dict "existingSecret" "" "key" "clientSecret" "value" "") -}}
{{- $set := dig "agentHosts" "github" dict .Values.controller -}}
{{- toYaml (mergeOverwrite $defaults (deepCopy $set)) -}}
{{- end }}

{{- define "orka.agentHostTemplate" -}}
{{- $resources := dict "requests" (dict "cpu" "250m" "memory" "1Gi") "limits" (dict "cpu" "4" "memory" "8Gi") -}}
{{- $defaults := dict "name" "copilotd" "storage" "20Gi" "resources" $resources
  "copilotdImage" "ghcr.io/github/copilotd:1.0.11@sha256:b813141cae80dd079ba3d4c3de0fd7de663827ae5815b56cdde114f734144a7b"
  "hostImage" "mcr.microsoft.com/devcontainers/go:1@sha256:8f1c83128e4bce9d745b1dc0f28f8c027e303d3886e2434966ff135296c41770" -}}
{{- $set := dig "agentHosts" "template" dict .Values.controller -}}
{{- $template := mergeOverwrite $defaults (deepCopy $set) -}}
{{- range $name := list "copilotdImage" "hostImage" -}}
{{- $_ := include "orka.validateAgentHostImage" (dict "name" (printf "controller.agentHosts.template.%s" $name) "ref" (get $template $name)) -}}
{{- end -}}
{{- toYaml $template -}}
{{- end }}

{{/*
The Agent Host Protocol endpoint is opt-in. AHP
workspaces are on only with a digest-pinned image; their Pods live in a
namespace the controller never shares with its watch or ACP runtime namespaces.
*/}}
{{- define "orka.ahpEnabled" -}}
{{- if dig "ahp" "enabled" false .Values.controller -}}true{{- end -}}
{{- end }}

{{- define "orka.ahpWorkspaceImage" -}}
{{- trim (toString (dig "ahp" "workspaceImage" "" .Values.controller)) -}}
{{- end }}

{{- define "orka.ahpWorkspacesEnabled" -}}
{{- if and (include "orka.ahpEnabled" .) (include "orka.ahpWorkspaceImage" .) -}}true{{- end -}}
{{- end }}

{{/*
Values reused from a release before AHP have no workspace namespace; they get
values.yaml's default. An explicitly empty one stays empty and is refused.
*/}}
{{- define "orka.ahpWorkspaceNamespace" -}}
{{- $ahp := dig "ahp" (dict) .Values.controller -}}
{{- if hasKey $ahp "workspaceNamespace" -}}
{{- trim (toString $ahp.workspaceNamespace) -}}
{{- else -}}
orka-ahp-workspaces
{{- end -}}
{{- end }}

{{- define "orka.validateAHP" -}}
{{- if include "orka.ahpEnabled" . -}}
{{- if not (and (dig "oidc" "issuer" "" .Values.controller) (dig "oidc" "audience" "" .Values.controller)) -}}
{{- fail "controller.ahp.enabled requires controller.oidc.issuer and controller.oidc.audience: AHP connection tokens are minted only for a person's own OIDC sign-in" -}}
{{- end -}}
{{- if not (trim (toString (dig "oidc" "allowedSubjects" "" .Values.controller))) -}}
{{- fail "controller.ahp.enabled requires controller.oidc.allowedSubjects: without it every OIDC sign-in is refused, so no one could mint or use an AHP token" -}}
{{- end -}}
{{- if and (trim (toString (dig "ahp" "workspaceClass" "" .Values.controller))) (not (dig "executionWorkspace" "dispatchEnabled" false .Values.controller)) -}}
{{- fail "controller.ahp.workspaceClass requires controller.executionWorkspace.dispatchEnabled: AHP turns run in the class's workspace, which the controller dispatches only then" -}}
{{- end -}}
{{- if include "orka.ahpWorkspacesEnabled" . -}}
{{- if not (regexMatch `^[^@\s]+@sha256:[a-f0-9]{64}$` (include "orka.ahpWorkspaceImage" .)) -}}
{{- fail "controller.ahp.workspaceImage must be pinned by digest: <repository>@sha256:<digest>" -}}
{{- end -}}
{{- $namespace := include "orka.ahpWorkspaceNamespace" . -}}
{{- if not $namespace -}}
{{- fail "controller.ahp.workspaceNamespace is required when controller.ahp.workspaceImage is set" -}}
{{- end -}}
{{- if or (eq $namespace .Release.Namespace) (eq $namespace (include "orka.watchNamespace" .)) (eq $namespace .Values.controller.acpRuntime.namespace) -}}
{{- fail (printf "controller.ahp.workspaceNamespace %q must differ from the Helm release namespace, controller.watchNamespace and controller.acpRuntime.namespace" $namespace) -}}
{{- end -}}
{{- if and .Values.controller.ahp.workspaceConnectorProvider (not .Values.controller.connectors.enabled) -}}
{{- fail "controller.ahp.workspaceConnectorProvider requires controller.connectors.enabled" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- define "orka.validateSingleNode" -}}
{{- $settings := .Values.singleNode | default dict -}}
{{- if and (hasKey $settings "enabled") (not (kindIs "bool" $settings.enabled)) -}}
{{- fail "singleNode.enabled must be a boolean" -}}
{{- end -}}
{{- $claims := dict "store" .Values.store.persistence "publisher" .Values.publisher.persistence -}}
{{- range $role, $persistence := $claims -}}
{{- $volume := get $persistence "volumeName" -}}
{{- if not (kindIs "string" $volume) -}}
{{- fail (printf "%s.persistence.volumeName must be a string" $role) -}}
{{- end -}}
{{- if and $volume (or (gt (len $volume) 253) (not (regexMatch "^[a-z0-9]([a-z0-9-]*[a-z0-9])?([.][a-z0-9]([a-z0-9-]*[a-z0-9])?)*$" $volume))) -}}
{{- fail (printf "invalid single-node persistent volume name for %s" $role) -}}
{{- end -}}
{{- end -}}
{{- $store := get .Values.store.persistence "volumeName" -}}
{{- $publisher := get .Values.publisher.persistence "volumeName" -}}
{{- if or $store $publisher -}}
{{- if not (and $settings.enabled .Values.store.persistence.enabled .Values.publisher.enabled $store $publisher) -}}
{{- fail "singleNode.enabled and both persistence.volumeName values are required for prebinding" -}}
{{- end -}}
{{- if or (eq $store $publisher) (ne .Values.store.persistence.accessMode "ReadWriteOnce") -}}
{{- fail "single-node prebinding needs distinct volumes with ReadWriteOnce access" -}}
{{- end -}}
{{- end -}}
{{- if .Release.IsUpgrade -}}
{{- range $role, $persistence := $claims -}}
{{- $claim := include (printf "orka.%sName" $role) $ -}}
{{- $volume := get $persistence "volumeName" -}}
{{- $existing := lookup "v1" "PersistentVolumeClaim" $.Release.Namespace $claim -}}
{{- if $existing -}}
{{- if and (not $volume) (hasKey ($existing.metadata.annotations | default dict) "storage.orka.ai/prebound-volume") -}}
{{- fail (printf "cannot remove the prebinding for persistent volume claim %s" $claim) -}}
{{- end -}}
{{- if and $volume $existing.spec.volumeName (ne $existing.spec.volumeName $volume) -}}
{{- fail (printf "cannot retarget existing persistent volume claim %s" $claim) -}}
{{- end -}}
{{- $liveClass := $existing.spec.storageClassName -}}
{{- if and $volume (ne $liveClass nil) -}}
{{- $class := $persistence.storageClass | default "" | toString -}}
{{- if ne $liveClass $class -}}
{{- fail (printf "%s.persistence.storageClass must match existing persistent volume claim %s (storageClassName: %q)" $role $claim $liveClass) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
