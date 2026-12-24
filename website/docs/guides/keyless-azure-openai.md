---
slug: /keyless-azure-openai
description: "Authenticating azure-openai Providers with a Microsoft Entra workload identity instead of an API key, for chat and AI Tasks."
---

# Keyless Azure OpenAI Providers

Many Azure deployments prefer or require Microsoft Entra ID over API keys, and
key-based auth is often disabled on Azure AI resources. An `azure-openai`
Provider can authenticate with an Entra workload identity instead of a key
from a Secret. No key is stored anywhere, and no token reaches a Pod: the
controller obtains short-lived tokens and adds them to the requests it sends.

Keyless Providers serve chat, the compatibility APIs, and
`type: ai` Tasks. The design is
[ADR 0058](https://github.com/orka-agents/orka/blob/e68231cc977e28247f250cfc1585cb4acb6e888a/docs/adr/0058-keyless-azure-openai-providers.md).

## How it fits together

1. In Azure, a **workload identity** (a user-assigned managed identity or an
   app registration) has a data-plane role on the Azure OpenAI resource, and a
   federated identity credential that trusts the Orka controller's Kubernetes
   ServiceAccount. No client secret is stored.
2. The controller is configured with that identity under a name, and with the
   exact endpoints its tokens may be sent to.
3. A **Provider** names the identity in `spec.auth.entra.identity` instead of
   setting `spec.secretRef`.
4. Chat and the compatibility APIs run in the controller, which adds the token
   to each model request.
5. An AI Task's worker sends its model requests to the controller instead,
   authenticated with the worker Pod's own ServiceAccount token. The controller
   checks that the request comes from that Task's current worker, for the
   Provider its Job was built with, on an Azure OpenAI chat completions or
   Responses path, and then forwards it with the token.

## Before you start

- A cluster whose ServiceAccount token issuer is reachable by Entra. On AKS,
  enable the OIDC issuer and read its URL with
  `az aks show -g <group> -n <cluster> --query oidcIssuerProfile.issuerUrl -o tsv`.
- An Azure OpenAI (or Azure AI Foundry) resource with a model deployment, and
  permission to assign roles on it.
- Orka installed with Helm in the namespace `team-a`. A release reconciles
  only its own namespace, so the Provider and Tasks below live there too.
- No privileged or `hostPath` Pod able to run on the controller's node, since
  one could read the controller's projected token from it: enforce at least
  the `baseline` Pod Security profile on `team-a`
  (`kubectl label ns team-a pod-security.kubernetes.io/enforce=baseline`;
  run it with `--dry-run=server` first, which lists running Pods that break
  the profile, and delete them), and on every other namespace whose Pods can
  be scheduled onto that node, or run the controller on dedicated nodes with
  the chart's `nodeSelector` and `tolerations`, together with admission
  control that keeps every other Pod from tolerating their taint or naming
  them in `spec.nodeName`. A taint alone keeps no one off
  ([Security](../concepts/security.md#agent-identities)).
- No Pod running as the controller ServiceAccount except the controller
  Deployment's own, no other Deployment or ReplicaSet (including scaled-to-zero
  ones) configured to run as it, and no ServiceAccount token Secret for it.
  Delete any, or move non-controller Deployments and ReplicaSets to another
  ServiceAccount, before you configure the identity, since pre-existing
  workloads or secrets could still obtain a token the federated credential
  trusts. The chart's admission policy keeps new ones from being created.

## Create the identity

This uses a user-assigned managed identity; an app registration with a
federated identity credential works the same way.

```bash
RG=<resource group>
MODELS=$(az cognitiveservices account show -g "$RG" -n <resource> --query id -o tsv)

az identity create -g "$RG" -n orka-models
CLIENT_ID=$(az identity show -g "$RG" -n orka-models --query clientId -o tsv)
TENANT_ID=$(az identity show -g "$RG" -n orka-models --query tenantId -o tsv)
PRINCIPAL_ID=$(az identity show -g "$RG" -n orka-models --query principalId -o tsv)

az role assignment create --assignee-object-id "$PRINCIPAL_ID" \
  --assignee-principal-type ServicePrincipal \
  --role "Cognitive Services OpenAI User" --scope "$MODELS"
```

The identity trusts no ServiceAccount yet. Federate it only after the chart
protects the ServiceAccount, as described below.

Role assignments can take a few minutes to apply.

## Configure the controller

Add the identity to the Helm values. `allowedEndpoints` lists the exact
`https` origins the identity's tokens may be sent to; a Provider whose
`baseURL` has another origin is refused.

```yaml
controller:
  providerIdentities:
    tokenAudience: api://AzureADTokenExchange
    identities:
      - name: models
        tenantID: <TENANT_ID>
        clientID: <CLIENT_ID>
        allowedEndpoints:
          - https://<resource>.openai.azure.com
```

The chart mounts a projected ServiceAccount token for the controller with
that audience, and installs the policy that stops other workloads from
obtaining a token the federated credential trusts. In the public cloud the
token scope defaults to `https://ai.azure.com/.default`. Other clouds use
their own token-exchange audience, and `tokenAudience`, every identity's
exchange audience, and the federated credential's `--audiences` must all
match it:

- Azure Government: set `cloud: AzureUSGovernment`, `scope`, and
  `tokenAudience: api://AzureADTokenExchangeUSGov`, and create the federated
  credential with `--audiences api://AzureADTokenExchangeUSGov`.
- Azure China: set `cloud: AzureChina`, `scope`, `exchangeAudience`, and the
  same value in `tokenAudience` and the federated credential.

See [`--provider-identities`](../reference/configuration.md) for every field.

### Federate the controller

Apply the values to the release, then federate the identity with the
controller's ServiceAccount. `protected_service_account` reads the
ServiceAccount from the release's own Deployment and refuses unless exactly
one Deployment matches, an admission policy of the release protects that
ServiceAccount in `team-a`, and a binding without `matchResources` enforces
that policy with `Deny` on every request. The helper confirms that this
release's own admission policy and binding are installed; it does not compare
their rules with the chart. Anyone who can edit cluster admission policies can
already weaken that protection, so they are inside the trust boundary of this
setup:

```bash
ISSUER=<cluster OIDC issuer URL>
RELEASE=<release name>

protected_service_account() {
  deploy=$(kubectl -n team-a get deploy -o name \
    -l app.kubernetes.io/instance="$RELEASE",app.kubernetes.io/component="$1") || return 1
  [ "$(printf '%s\n' "$deploy" | grep -c .)" = 1 ] ||
    { echo "expected exactly one $1 Deployment for $RELEASE" >&2; return 1; }
  sa=$(kubectl -n team-a get "$deploy" -o jsonpath='{.spec.template.spec.serviceAccountName}') || return 1
  [ -n "$sa" ] || { echo "$deploy names no ServiceAccount" >&2; return 1; }
  policy=$(kubectl get validatingadmissionpolicy -l app.kubernetes.io/instance="$RELEASE" -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.variables[?(@.name=="controllerServiceAccount")].expression}{"\t"}{.spec.matchConditions[?(@.name=="controller-namespace")].expression}{"\n"}{end}' |
    awk -F'\t' -v sa="'$sa'" -v ns="request.namespace == 'team-a'" '$2 == sa && $3 == ns {print $1}')
  [ "$(printf '%s\n' "$policy" | grep -c .)" = 1 ] ||
    { echo "no admission policy of $RELEASE protects $sa in team-a" >&2; return 1; }
  kubectl get validatingadmissionpolicybinding -o jsonpath='{range .items[*]}{.spec.policyName}{"\t"}{.spec.validationActions}{"\t"}{.spec.matchResources}{"\n"}{end}' |
    awk -F'\t' -v p="$policy" '$1 == p && $2 ~ /"Deny"/ && $3 == "" {ok = 1} END {exit !ok}' ||
    { echo "admission policy $policy has no binding that enforces it with Deny on every request" >&2; return 1; }
  echo "system:serviceaccount:team-a:$sa"
}
```

Then federate the controller:

```bash
ORKA_SA=$(protected_service_account controller) &&
  az identity federated-credential create -g "$RG" --identity-name orka-models \
    --name orka-controller --issuer "$ISSUER" --subject "$ORKA_SA" \
    --audiences api://AzureADTokenExchange
```

## Create the Provider

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Provider
metadata:
  name: azure-keyless
  namespace: team-a
spec:
  type: azure-openai
  baseURL: https://<resource>.openai.azure.com
  azure:
    deploymentName: <deployment>
  auth:
    entra:
      identity: models
```

The `baseURL` must be the resource's origin, without a path or query.

`spec.auth` is managed with Kubernetes RBAC: the REST API cannot set or change
it. Check that the identity can obtain a token:

```bash
kubectl -n team-a get provider azure-keyless \
  -o jsonpath='{.status.ready}{"  "}{.status.conditions[?(@.type=="CredentialReady")].reason}{"\n"}'
```

`TokenIssued` means it works. `TokenRefused` carries Entra's error code (for
example a missing federated credential), and `IssuerUnavailable` means Entra
did not answer and the controller is retrying.

## Use it

Select the Provider like any other, in chat, the compatibility APIs, an Agent's
model configuration (as the Provider or a fallback), or an AI Task:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Task
metadata:
  name: summarize
  namespace: team-a
spec:
  type: ai
  ai:
    prompt: Summarize the release notes.
    model: <deployment>
    providerRef:
      name: azure-keyless
```

Read-only AI Tasks have no ServiceAccount token, so they cannot authenticate to
the controller, and other Task types run code that the controller cannot
restrict to model calls. Both fail with a message that names `spec.auth`; use a
key-based Provider for them.

## Agent Tasks through the provider auth proxy

Built-in ACP runtimes (Codex, Claude, Copilot, OpenCode) never use a Task's
Provider: every model call goes through the deployment's
`orka-provider-auth-proxy`, which forwards it to one `upstreamBaseURL`. The
proxy can authenticate that upstream keylessly. It exchanges a projected token
of its own ServiceAccount for an Entra token of one identity, and sends that
token only to the upstream's origin. Runtime and supervisor Pods never hold it.

```yaml
providerProxy:
  enabled: true
  # The resource's /openai base. Runtimes add /v1/... to it.
  upstreamBaseURL: https://<resource>.openai.azure.com/openai
  egress:
    - to:
        - ipBlock: {cidr: 192.0.2.0/24}
        - ipBlock: {cidr: 198.51.100.0/24}
      ports: [{protocol: TCP, port: 443}]
  entra:
    identity: models
    identities:
      - name: models
        tenantID: <tenant-id>
        clientID: <client-id>
        allowedEndpoints: [https://<resource>.openai.azure.com]
```

Set `upstreamBaseURL` to the resource's `/openai` base, not `/openai/v1`. The
proxy appends each runtime's request path, such as `/v1/responses`, to it, so a
`/openai/v1` base would send requests to `/openai/v1/v1/responses`. In Entra
mode the proxy refuses to start with a base that ends in `/v1`.

Set `providerProxy.egress` explicitly for an external upstream. Replace the
example CIDRs with the networks the proxy uses to reach the Entra authority
(`login.microsoftonline.com` by default) and the Azure resource, respectively.
Use the destinations appropriate for your cluster's egress setup. The chart
adds DNS access separately.

### Proxy federation preflight

Before creating the federated credential:

1. Install the release in Entra mode and verify that the proxy's
   ValidatingAdmissionPolicyBinding enforces `Deny` in the release namespace.
2. Check for existing Pods, workload templates (including scaled-to-zero
   workloads), and `kubernetes.io/service-account-token` Secrets that reference
   the proxy ServiceAccount. Only the proxy Deployment, its ReplicaSets, and
   their Pods should use the account. Delete unauthorized Pods and token
   Secrets, and remove the reference from any other workload. Admission does
   not remove existing workloads or invalidate tokens already issued. If you
   cannot rule out prior use, use a fresh, protected account, for example by
   installing a separate release with a distinct proxy name.
3. On every node that can host the proxy, prevent privileged and `hostPath`
   workloads from accessing its projected token, even if they use a different
   ServiceAccount. Enforce at least the `baseline` Pod Security profile (or
   equivalent admission controls) for workloads in every namespace that can
   schedule Pods onto those nodes, and remove any existing noncompliant
   workloads that can run there. Protecting only the controller's nodes or only
   the release namespace is not sufficient if the proxy can share nodes with
   other workloads outside that protection.
4. Restrict write access to the named proxy Deployment to trusted operators
   and their release automation. The admission policy trusts the Deployment by
   name, so anyone who can change its Pod template can run code with access to
   the projected token.

Give the identity the `Cognitive Services OpenAI User` role on the resource.
Install the release with these values, then federate the identity with the
proxy's ServiceAccount. Define `ISSUER`, `RELEASE` and
`protected_service_account` with the first block of
[Federate the controller](#federate-the-controller); the function refuses unless the
release's admission policy and its `Deny` binding protect it. In Entra
mode the proxy forwards only the Responses, chat completions and model list
operations the runtimes use, and answers `403` to any other method or path.
If the identity issuer cannot issue a token, the proxy answers `503` and
forwards nothing.

```bash
PROXY_SA=$(protected_service_account provider-auth-proxy) &&
  az identity federated-credential create -g "$RG" --identity-name orka-models \
    --name orka-provider-auth-proxy --issuer "$ISSUER" --subject "$PROXY_SA" \
    --audiences api://AzureADTokenExchange
```

The chart names that ServiceAccount after its fullname cut to 43 characters,
plus `-provider-auth-proxy`, and `fullnameOverride` or `nameOverride` change
the fullname, so read the name from the release's own Deployment instead of
deriving it. Selecting by release keeps another release's proxy in the same
namespace from being federated by mistake.

The model each runtime sends reaches the upstream unchanged, so Agents can use
different deployments behind the same origin. Agent Tasks never name a
Provider: an Agent with a runtime cannot also set `providerRef`, so the proxy
alone decides where their model calls go.

Azure OpenAI's `/openai` base serves the OpenAI APIs that the Codex, Copilot
and OpenCode runtimes call, but not the Anthropic Messages API that Claude
calls. With the proxy in Entra mode, the chart passes
`--acp-provider-proxy-entra-identity` to the controller, which then fails
built-in `claude` agent Tasks with a message that names the Messages API
instead of starting a runtime whose first model call would fail. That includes
`claude` Tasks bound, queued, or reserved before Entra mode was turned on that
have not yet been admitted to run.

Because the proxy's ServiceAccount is federated with the identity, the chart
also protects it with the admission policy that protects the controller's
ServiceAccount. Admission permits only the proxy Deployment's Pods to run as
it, permits only the kubelet to request tokens, and denies creation of token
Secrets for it. In the release namespace it denies `pods/exec` and
`pods/attach` by name alone: any Pod whose name starts with the proxy Deployment
name plus `-` (truncated to 58 characters) is denied, even an unrelated Pod
that uses another ServiceAccount. The cluster must support
ValidatingAdmissionPolicy. Revoke the federated credential before disabling
or removing this protection.

## Limits

- Only `azure-openai` Providers can be keyless.
- The controller relays only the Azure OpenAI chat completions and Responses
  paths, at most 64 requests at a time across all Tasks, each up to 30
  minutes, with responses up to 64 MiB. A controller restart ends relayed
  requests in flight; the AI Task can then fail, and needs to be run again.
- Deleting or replacing the Provider, switching it to `secretRef`, or removing
  the identity from the controller refuses the next relayed request once the
  controller sees the change. A request already being relayed runs to
  completion, within its 30-minute bound.
