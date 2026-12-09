# 58. Keyless Azure OpenAI Providers authenticate in the controller

Date: 2026-11-20

## Status

Accepted. Covers `Provider.spec.auth.entra` for `azure-openai` Providers in the
controller and for `type: ai` Tasks through a controller relay, and keyless
upstream authentication in the provider auth proxy for agent Tasks on built-in
ACP runtimes. Other provider types, other Task types, and read-only AI Tasks
stay key-based.

## Context

Many Azure deployments prefer or require Microsoft Entra ID over API keys, and
key-based auth is often disabled on Azure AI resources. Until now an
`azure-openai` Provider could only present a key from `spec.secretRef`, and
the key reached every Pod that used the Provider: chat in the controller, the
compatibility APIs, and AI worker Pods as an env var.

Entra workload identity removes the key, but an Entra access token is itself a
bearer credential for every deployment the identity may call, for up to an
hour. Handing one to a worker Pod would leave the same exposure a key has:
anything the Task runs could copy it and use it elsewhere until it expires.

## Decision

- An operator configures named workload identities on the controller
  (`--provider-identities`). Each has a tenant, a client ID, a cloud, and the
  exact `https` origins its tokens may reach. The controller presents a
  projected ServiceAccount token, audienced to the identities' exchange
  audience, as their federated credential. The chart protects that
  ServiceAccount with the admission policy agent identities already use.
- A Provider names an identity in `spec.auth.entra.identity` instead of
  `spec.secretRef`; CEL requires exactly one. The REST API cannot set or change
  `spec.auth`, so choosing an identity is a Kubernetes RBAC decision.
- Only the controller ever holds an Entra token. It caches tokens for at most
  five minutes, sends them only to the Provider's origin when that origin is in
  the identity's allowed endpoints, never follows a redirect, and reports
  issuance in the `CredentialReady` condition with the issuer's error code only.
- AI worker Pods get no key and no token. The Job records which Provider each
  keyless slot was built for (namespace, name, UID) in a controller-reserved
  env var. The worker's Azure SDK keeps the Provider's real base URL, and a
  transport rewrites each request to the controller's internal relay,
  authenticated with the worker's ServiceAccount token.
- The relay forwards a request only when every check holds: it is a `POST` to
  one of the two Azure OpenAI paths the AI worker uses (deployment chat
  completions, Responses), with only an `api-version` query; the caller is the
  current worker Pod of a running `type: ai` Task, and the Job is the Task's
  current Job; the slot is one the Job recorded; and the Provider still has the
  recorded UID and is a Ready keyless `azure-openai` Provider. The relay adds
  the token and filters headers both ways like the provider proxy.
- Read-only AI Tasks, whose Pods have no ServiceAccount token, and other Task
  types fail with a clear message when they would use a keyless Provider.

### Agent Tasks through the provider auth proxy

Built-in ACP runtimes never use a Task's Provider: every model call goes
through `orka-provider-auth-proxy`, so the proxy, not the Provider, decides
where an agent Task's model calls go and with which credential.

- The proxy's Entra mode (`upstreamEntra`, enabled by
  `--upstream-entra-identities`, `--upstream-entra-identity` and
  `--upstream-entra-token-file`) exchanges the proxy's own projected
  ServiceAccount token for an Entra token of one identity, in the controller's
  `--provider-identities` format. Only the proxy Pod holds that credential and
  token; runtime and supervisor Pods keep only the proxy's shared bearer.
- `newUpstreamEntra` refuses to start the proxy unless the upstream is https,
  its origin is in the identity's allowed endpoints, and its path does not end
  in `/v1`. Runtimes send `/v1/...` paths and `providerproxy.Target` appends
  them to the upstream base, so the base must be the resource's `/openai` path;
  a `/openai/v1` base would reach `/openai/v1/v1/...`.
- `upstreamEntra.authenticate` checks every request's origin against the pinned
  upstream origin before it attaches the token, even though `ServeHTTP` always
  joins the request path onto the upstream base, so the token stays pinned if
  that routing changes. The token is never logged or returned to the caller.
- In Entra mode the proxy forwards only the model operations the OpenAI-style
  runtimes use: `POST /v1/responses`, `POST /v1/responses/compact`,
  `POST /v1/chat/completions` and `GET /v1/models`. `ServeHTTP` answers `403`
  to any other method or path before it reads the body or obtains a token, and
  `upstreamEntra.authenticate` checks the final upstream URL against the same
  list. The identity's role on the resource is therefore used only for model
  calls.
- When no token can be obtained (`errUpstreamToken`), the proxy answers `503`
  and forwards nothing.
- The runtime's request body passes through unchanged, so each Agent's model or
  deployment name reaches the upstream.
- Agent Tasks never name a Provider: `validateTaskAgentCompatibility` and
  `AgentReconciler.validateAgent` refuse an Agent that sets both `runtime` and
  `providerRef`. The proxy alone decides where their model calls go, so the
  controller has no Provider to match against the proxy's identity.
- Azure OpenAI's `/openai` base serves the OpenAI APIs that the Codex, Copilot
  and OpenCode runtimes call, not the Anthropic Messages API that Claude calls.
  The chart passes `--acp-provider-proxy-entra-identity` to the controller in
  Entra mode, and `checkBuiltInRuntimeServedByProviderProxy` then fails built-in
  `claude` agent Tasks before a runtime starts, with a message that names the
  Messages API. A Task bound before Entra mode was turned on skips planning, so
  `queueACPRuntimeTask` applies the same check to the verified binding's frozen
  runtime type (`checkBoundRuntimeServedByProviderProxy`) and fails it before it
  is queued. Routing Claude to Foundry's Anthropic endpoint would need
  protocol-aware routing in the proxy, which this mode does not do.
- The proxy's ServiceAccount is federated with the identity, so anything that
  runs as it, or obtains a token for it, can get the identity's Entra tokens
  and use them wherever the identity has a role. The chart renders
  `orka.serviceAccountProtectionPolicy`, the rules of
  `config/admission/controller_serviceaccount_protection.yaml`, for the proxy's
  ServiceAccount and Deployment as it does for the controller's: only that
  Deployment's Pods may be created to run as it, only the kubelet may request
  tokens, and token Secret creation is denied. Connect requests for exec or
  attach do not carry the Pod, so the policy denies them in the release
  namespace by name alone: the Deployment name plus `-` (truncated to 58
  characters) also matches unrelated Pods with that prefix.
  Follow the [proxy federation preflight](../../website/docs/guides/keyless-azure-openai.md#proxy-federation-preflight)
  before federating. The admission binding is not enough: isolate the projected
  token on every node that can host the proxy, and restrict writes to the proxy
  Deployment to trusted operators and their release automation. Revoke the
  federation before disabling or removing protection.

## Consequences

- A compromised worker can make model calls only through the relay, only to its
  own Provider's two paths, and only while its Task runs. It cannot take a
  credential elsewhere, and replacing or re-keying the Provider refuses its
  next request; a request already relayed finishes within its bound.
- Every relayed model call passes through the controller, which bounds them (64
  in flight, 64 MiB per response, 30 minutes per request). A controller restart
  ends in-flight relayed calls; the worker sees a failed answer, not a complete
  one, and the AI Task can fail and need to be run again.
- Adding a provider type, path, or Task type to keyless auth means extending the
  relay's allowlist and this record, not handing out tokens.
