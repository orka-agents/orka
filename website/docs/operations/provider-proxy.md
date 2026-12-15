---
slug: /provider-proxy
description: "Connect built-in coding agents to your model gateway."
---

# Provider proxy

This step is optional. You only need it to run built-in coding agents, which
are `type: agent` Tasks running Codex, Claude Code, GitHub Copilot CLI, or
OpenCode. Install Orka first, then come back here.

:::tip[Fastest path]
Have an OpenAI API key? Jump to [With provider API keys](#with-provider-api-keys),
then [Connect the gateway](#connect-the-gateway). Have an OpenAI Codex or
GitHub Copilot subscription instead? Use
[With a Codex subscription](#with-an-openai-codex-subscription) or
[With a GitHub Copilot subscription](#with-a-github-copilot-subscription).
Either way it is one gateway install, one values file, and one `helm upgrade`.
:::

AI-worker tasks, `type: ai`, do not use a gateway. They read your
[Provider resources](../reference/resources.md#provider) and their API-key
Secrets directly, and they work as soon as Orka is installed.

Coding agents are different. They are third-party CLIs, so Orka never hands
them a provider API key. Instead, they talk to a model gateway that you run and
that holds the real credentials:

```text
coding agent → session proxy → Orka auth proxy → your gateway → model provider
```

Orka's auth proxy authenticates each runtime request and forwards it to your
gateway. Coding agents receive only a session token and permission to use
their configured model. The gateway supplies its own provider credentials.

:::tip[Video demo]
Watch [Compare hosted and routed agents on the same workload](https://www.youtube.com/watch?v=L6W3IPuLmeQ).
:::

## Choose a model gateway

Choose a gateway that serves the APIs your agents need and preserves their
retry semantics. Codex uses the
OpenAI Responses API, Claude Code uses the Anthropic Messages API, and OpenCode
uses Chat Completions. [Vekil](https://github.com/sozercan/vekil) is the gateway
Orka's own tests use, and the example below installs it.
[agentgateway](https://agentgateway.dev/) is another option.

Whatever you choose, configure its providers and models, and verify a model
request succeeds through it before connecting Orka.

### When Codex is rate limited

**Retries are off by default.** On an operator-qualified route, the session
proxy can resend a direct, streaming Codex inference POST to the exact `/v1/responses`
endpoint if the auth proxy confirms **HTTP 429** from that route before
anything is relayed to Codex. Unqualified requests still report the failure;
the session proxy does not replay them or apply the retry timeout. With
[auth proxy retries](#retrying-in-the-auth-proxy-for-a-pass-through-upstream)
enabled, the auth proxy may resend them instead. The original send
counts toward a maximum of three. Once a qualified 429 is observed, backoff,
retry response headers, and reading the final HTTP error body share a
30-second budget from the first send. If a retry returns 503 and its body
stalls, for example, the proxy keeps the 503
and the bounded detail received so far; it does not send again. It allows up
to one additional second to write the known error to Codex, even if the
initial 429 headers arrived after the window. This does not extend upstream
reads. Neither an initial 503 nor a successful stream gets this retry timeout.

The proxy uses the longest valid `Retry-After` (seconds or HTTP date),
`retry-after-ms` or `x-ms-retry-after-ms` hint. Fractional milliseconds
round up to the next whole millisecond. Without a valid hint
it waits 250 ms, then 500 ms. A wait that cannot fit the budget, request
deadline or active prompt lease returns the last 429 without retrying early.
On exhaustion, the final status and sanitized provider detail still reach
prompt failure accounting.

Retries share the original inference turn. Closing prompt admission stops
backoff and cancels any retry still waiting for response headers. A response
already being relayed can drain. This does not undo a POST the gateway already
received or erase the 429 already observed. If that rejection
settles the prompt before Codex acknowledges cancellation, the result is
`Failed`, not `Cancelled`. A lost connection, a 503, or an error inside a
200 stream is **not** a rejection that permits replay. Other routes (including
compaction, query-bearing requests and tools) and other runtimes do not use
this policy. No Task, ACP prompt or tool is retried.

Unless auth proxy retries are enabled, the session proxy is the only retry
owner in this Orka path. The Codex
profile disables native HTTP retries, stream reconnects and unbounded
connection retries; the ACP adapter submits the turn to Codex, and the Orka
auth proxy forwards the nonempty inference POST without a rewindable body.
Neither Orka hop lets an `Idempotency-Key` or `X-Idempotency-Key` trigger a
Go transport retry of this POST on a reused connection. The limit counts sends
**to the configured gateway**, not calls inside it. Orka cannot verify whether an
external gateway or provider retries, fails over, or reports a 429 after doing
work. For an end-to-end single retry owner, use a single-send gateway route
that returns 429 only for rejected requests and verify at its upstream.

#### Qualifying one route

Qualify the entire chain, not a model name or the shared auth-proxy Service.
Use a dedicated gateway DNS name whose first label ends in `-` and at least
six lowercase hex digits identifying an immutable revision. Freeze its image,
single-send route configuration, public model and physical deployment. An
accepted provider response must never be translated into a replayable 429.
Use a **new name** if any of these change; neither DNS nor a digest in a
Service name verifies how an operator configured the backend.

For example, a qualified gateway origin `http://gateway-a1b2c3.example.svc:1337`
and public model `example-model` give frontend Service name
`codex-429-24450096f2a7fa4adfb33fa6bca21e25`. Its suffix is the first 32
lowercase hex digits of SHA-256 over these exact UTF-8 bytes:
`orka-codex-429-v1\n<gateway origin>\n<model>\n` (`\n` denotes a newline).

| Operator-owned startup setting | Value for this example |
|---|---|
| Auth proxy `--upstream-base-url` (env default `ORKA_PROVIDER_AUTH_PROXY_UPSTREAM_BASE_URL`) | `http://gateway-a1b2c3.example.svc:1337` |
| Auth proxy `ORKA_PROVIDER_AUTH_PROXY_CODEX_429_RETRY_BASE_URL` | `http://gateway-a1b2c3.example.svc:1337` |
| Auth proxy `ORKA_PROVIDER_AUTH_PROXY_CODEX_429_RETRY_MODEL` | `example-model` |
| Runtime `ORKA_ACP_PROVIDER_PROXY_BASE_URL` (existing controller setting `--acp-provider-proxy-base-url`) | `http://codex-429-24450096f2a7fa4adfb33fa6bca21e25.example.svc:8080` |
| Runtime `ORKA_ACP_CODEX_429_RETRY_BASE_URL` | `http://codex-429-24450096f2a7fa4adfb33fa6bca21e25.example.svc:8080/v1` |
| Runtime `ORKA_ACP_CODEX_429_RETRY_MODEL` (must match frozen `ORKA_ACP_MODEL`) | `example-model` |

Set each qualification pair independently in reviewed, immutable startup
configuration (for example the digest-pinned runtime image), **not** from
the current request or by copying whatever destination is active. The auth
proxy pin has no path; the supervisor pin includes the effective `/v1`.
A partial or malformed opt-in fails startup. An unset pair or a valid pin
that does not match the active route cannot authorize a retry. Neither
component guesses qualifications from a provider response or client header.

Both the original request (before normalization) and the forwarded body must
contain one literal lowercase `model` matching the pin and one literal
lowercase `stream` set to boolean `true`. Escaped selector names do not
qualify; escaping inside text or tool data does not change qualification.
Non-streaming, ambiguous, provider-state or compaction
operations and routing overrides are not qualified. Ordinary messages, tool
definitions and prior tool results do not authorize or prevent a retry.

For each send the supervisor issues a fresh challenge. Only the auth proxy
may confirm it, after checking its own egress pin, the bounded request body,
and the upstream status. The auth proxy sends confirmed 429 headers promptly,
then reads up to 4 KiB of rejection detail for up to 250 ms. It bounds writes
to the supervisor as well, allowing one extra second. The supervisor
waits for the body to finish before resending, so the auth proxy has closed
the gateway response and released its slot. If the retry deadline arrives
first, the supervisor keeps the known 429 and the detail received so far.
Other responses keep streaming normally.
A conditional resend uses a distinct HTTP
authentication scheme with the existing proxy credential: an older,
Bearer-only proxy rejects it instead of forwarding it unchecked. Neither
the child nor the provider receives these internal headers. Use both upgraded components and
keep the legacy Service separate for rollback. Remove the opt-ins to disable
replay; native Codex retries remain disabled either way. No new controller
field is required.

#### Vekil and Azure/Foundry

**Vekil v0.14.14 does not meet that Codex retry contract.** Its Responses
handler can turn an upstream HTTP 200 into an HTTP 429 if the first SSE event
is `response.failed` with `rate_limit_exceeded`. This can happen without a
`Retry-After` hint, or [even when the failed response reports token usage](https://github.com/sozercan/vekil/blob/554f8e261f477a5b45eb08442b82f9cee485c38a/proxy/responses_failure_translate_test.go#L857-L885).
Orka sees the gateway's 429, not the original 200. Neither the error text nor
the presence of a delay distinguishes it from a rejected POST. Do not use
this route for automatic Codex retries until the gateway preserves accepted
streams and is verified to make a single physical send per request.

Once Vekil has sent HTTP 200, a later rate-limit event stays in the stream.
In its [access log](https://github.com/sozercan/vekil/blob/554f8e261f477a5b45eb08442b82f9cee485c38a/server/server.go#L340-L385),
`status=200, stats_status=429` means the stream failed **after** headers were
committed. It neither authorizes replay nor proves what Azure returned on
the wire before that event.

The `providers[].models` example below omits `schema_version`, selecting
version 1: a persistent upstream HTTP 429 can cause three physical sends
for one request to Vekil. A version 2 **explicit** `model_routes` entry with
`routing.mode: primary_only`, `max_target_attempts: 1` and
`max_upstream_sends: 1` caps each gateway operation at one send. It does
**not** disable conversion of an early failed stream into HTTP 429.

Vekil's [Azure cooldown](https://github.com/sozercan/vekil/blob/554f8e261f477a5b45eb08442b82f9cee485c38a/docs/troubleshooting.md#L66-L120)
applies to explicit `azure-openai` routes. It can delay *subsequent* requests
after a throttle with valid reset information, or a successful response with
an exhausted balance and reset. Aliases share the cooldown by resource origin
and deployment within one Vekil process. It does not reserve TPM or RPM before
every send or coordinate other replicas and callers. Neither completed token
usage nor the model's context window tells a session how much deployment
capacity remains. Preventing a burst requires bounded, cancellable admission
before each physical model send, against the same operator-allocated deployment
budget across callers and replicas. This is not a feature of Vekil v0.14.14.

### Retrying in the auth proxy for a pass-through upstream

Some upstreams relay the provider's own response status unchanged: the
provider endpoint itself, or a credential proxy that neither retries nor
rewrites streams. For these, the auth proxy sees the provider's status as the
provider sent it, so it can retry on its own instead of through a qualified
Codex route:

```yaml
providerProxy:
  upstreamRetry:
    enabled: true
    bufferBytes: 33554432
```

With it enabled, the auth proxy resends a request in three cases, all before
it has relayed any response header or byte to the runtime:

- The upstream answered with HTTP **429**.
- The upstream answered with a 2xx event stream that refuses the request for
  rate limiting before any output. See
  [A rate limit inside a 200 stream](#a-rate-limit-inside-a-200-stream).
- The connection failed before the proxy finished trying to write the
  request, for example when the dial or TLS handshake failed. The provider
  can't have received it.

It never resends:

- once writing the request has ended, even if it failed partway or no
  response arrived;
- once a stream has sent any event other than `response.created` or
  `response.in_progress`, so a rate limit that follows model output still
  ends the stream;
- for a stream error that isn't a rate limit, or for any other status.

Each request gets at most three sends. The proxy waits for the longest
`Retry-After`, `Retry-After-Ms` or `X-Ms-Retry-After-Ms` hint, or a jittered
backoff from 500 ms when there is none. Retries stop 60 seconds after the
first send. If a hint would wait past that, the proxy relays the refusal at
once with its original status, headers and body, and if a wait ends past it,
the proxy relays the last refusal instead of sending again. That leaves the last send at least a
minute of the runtime's two-minute response-header timeout. A request whose
headers come only after a long non-streaming generation may still time out
downstream after a late retry. It logs one line per retry with the
attempt, status and delay, and never the request.

To resend a request, the proxy keeps its body in memory until the response
starts. It doesn't hold a body larger than 4 MiB, and `bufferBytes` (default
32 MiB, a quarter of the default memory limit) caps the total held across all
in-flight requests. A chunked body found to be larger keeps its first 4 MiB
counted until it has been sent. A request that doesn't fit streams through as
before, without a retry. Raise `bufferBytes` together with
`providerProxy.resources.limits.memory`.

A request waiting to retry keeps its slot under `--max-concurrent-requests`
(`ORKA_PROVIDER_AUTH_PROXY_MAX_CONCURRENT_REQUESTS`, default 32). While the
provider is throttling, waiting requests can fill every slot, and the proxy
then answers new requests with its own 429 without sending them. Size the
limit for the number of concurrent sessions you expect to be throttled.

Requests that carry a qualified Codex challenge are never retried here, so
the session proxy stays their only retry owner.

The option is off by default for two reasons:

- A gateway upstream can report HTTP 429 after it has accepted the request
  (see [Vekil and Azure/Foundry](#vekil-and-azurefoundry)). Resending that
  request repeats work the model already did.
- Clients that keep their own retries would multiply the sends for each
  request. Built-in Codex runtimes disable theirs; other runtimes may not.

To turn it off, set `providerProxy.upstreamRetry.enabled: false`, or drop the
`--upstream-retry` flag (`ORKA_PROVIDER_AUTH_PROXY_UPSTREAM_RETRY`).

#### A rate limit inside a 200 stream

An Azure OpenAI deployment over its per-minute token limit can accept a
streamed Responses call with HTTP 200 and then end the stream with an `error`
or `response.failed` event whose error code is `rate_limit_exceeded`. With
`providerProxy.upstreamRetry.enabled: true`, the auth proxy holds the start of
each 2xx `text/event-stream` response, headers included, until it can tell
whether the stream is such a refusal:

- If the first event other than `response.created` or `response.in_progress`
  is an `error` or `response.failed` event whose structured error code is
  `rate_limit_exceeded` or `429`, or whose error type is `rate_limit_error`,
  the proxy waits as it would for a 429, then closes that response and
  resends. Until then it keeps the refused response open, with its held bytes
  counted against `bufferBytes`, so it can still relay it unchanged if the
  wait ends past the retry window. The runtime never receives the refused
  stream. The proxy takes the hint
  from the response headers only, never from the error message, so it
  usually waits the backoff.
- Anything else ends the hold, and the proxy relays the held bytes and the
  rest of the stream unchanged: any other event, an error with another code
  or only a message, a failed response that reports output or output tokens,
  malformed or conflicting JSON, or an event without its closing blank line.
- The hold also ends, with the stream relayed unchanged, after 10 seconds or
  when the retry window closes if that is sooner, once 1 MiB is held, or
  when the runtime disconnects. `response.created` and `response.in_progress`
  repeat the request's instructions and tools, so a large prelude is normal.
  A prelude event longer than 4 KiB is recognised by its leading `type`
  field alone and is not buffered for parsing.

While a stream is held, the runtime sees nothing, so successful streams also
reach it only once their first output event arrives. Output events are
relayed as soon as they arrive.

A refused stream counts as a send toward the same three-send, 60-second
budget as an HTTP 429, and the two can mix. When the budget runs out, the
proxy relays the last response exactly as the upstream sent it: a refused
stream stays an HTTP 200 with its events and is never rewritten as a 429.
Each hold counts a 32 KiB read buffer and every byte it holds against
`bufferBytes` until the held bytes have been relayed. When the next bytes
don't fit, the hold ends and the stream is relayed unchanged without a
retry. The log line for this retry reads
`status=200 stream=rate_limited`.

### When a rate limit fails a prompt

If a prompt's final inference request was refused for rate limiting, the
prompt fails with code `provider_rate_limited` instead of
`provider_upstream_error`. That covers an HTTP 429 and a refusal inside a
stream before any output, whether or not a proxy retried it first. The
message says which one it was. It adds the provider's `Retry-After`,
`Retry-After-Ms` or `X-Ms-Retry-After-Ms` hint when the response had one,
capped at one hour, and keeps the same sanitized, length-limited provider
detail as other upstream failures. A rate limit after model output, or any
other stream error, still fails with `provider_upstream_error`. Orka never
retries the prompt itself, because tools may already have run. To make these
failures rarer, raise the deployment's limit, run fewer prompts at once, or
enable auth proxy retries for a pass-through upstream.

The Task reports the failure as execution reason `ProviderRateLimited` with
the message `rate limited by provider (retry after 60s)`, or
`rate limited by provider` when the provider gave no hint. Match on the
reason rather than on `PromptFailed`, which stays the reason for every other
failed prompt.

### Holding new prompts while a provider is limited

When a prompt fails with `ProviderRateLimited` and the provider's hint is 30
seconds or more, the controller stops starting new prompts for that provider
kind and model until the hint expires, up to one hour. Queued Tasks that
would use a RuntimePool with that provider kind and model stay `Queued` with
reason `WaitingForProvider` and start on their own afterwards. Tasks on other
models, prompts already running, and Tasks on external runtimes are not
affected. A hint under 30 seconds starts no hold, and the auth proxy's
upstream retry still handles it. A longer hint later replaces a shorter hold;
a shorter one never shortens it.

The hold lives in controller memory, so a controller restart clears it. The
controller counts holds in `orka_acp_provider_rate_limit_backoffs_total` and
the Tasks it holds in `orka_acp_provider_rate_limit_held_tasks_total`, both by
provider kind, and logs each hold with its expiry.

## Example: Vekil on the same cluster

[Vekil](https://github.com/sozercan/vekil) is a small reverse proxy that fronts
GitHub Copilot, OpenAI, Azure OpenAI, Anthropic, and other providers behind one
endpoint. It ships as a container image, `ghcr.io/sozercan/vekil`, listening on
port 1337. Run it as a Deployment and Service named `vekil` in a `vekil-system`
namespace, following its [getting started](https://github.com/sozercan/vekil/blob/main/docs/getting-started.md)
and [configuration](https://github.com/sozercan/vekil/blob/main/docs/configuration.md)
docs, and give it credentials in one of the ways below. Each is a Vekil configuration;
Vekil's [provider routing](https://github.com/sozercan/vekil/blob/main/docs/provider-routing.md)
and [provider API keys](https://github.com/sozercan/vekil/blob/main/docs/provider-api-keys.md)
pages have the details and more providers.

### With provider API keys

Vekil reads provider keys from environment variables that you back with
Kubernetes Secrets, referenced from a providers file with `api_key_env`. Never
put a key in the file itself. This example exposes one OpenAI model; keep the
model IDs you plan to use in Orka.

```yaml title="providers.yaml"
providers:
  - id: openai
    type: openai-compatible
    default: true
    base_url: https://api.openai.com/v1
    api_key_env: OPENAI_API_KEY
    models:
      - public_id: gpt-6-astra
        deployment: gpt-6-astra
        endpoints:
          - /responses
          - /chat/completions
```

For Azure OpenAI, use `type: azure-openai` with your resource's base URL and
deployment names:

```yaml
providers:
  - id: azure-openai
    type: azure-openai
    default: true
    base_url: https://<resource>.cognitiveservices.azure.com/openai/v1
    api_key_env: AZURE_OPENAI_API_KEY
    models:
      - public_id: gpt-6-astra
        deployment: <your-deployment-name>
        endpoints:
          - /responses
```

Mount the file as Vekil's `--providers-config` and set `OPENAI_API_KEY` (or the
name you chose) from a Secret in the Vekil Deployment.

### With an OpenAI Codex subscription

Vekil can use the ChatGPT login that the Codex CLI stores after `codex login`.
Copy that file into a Secret and mount it into the Vekil Deployment at the
Codex home path Vekil documents:

```bash
codex login
kubectl -n vekil-system create secret generic codex-auth \
  --from-file=auth.json="$HOME/.codex/auth.json"
```

```yaml title="providers.yaml"
providers:
  - id: openai-codex
    type: openai-codex
    default: true
```

When the stored login expires, run `codex login` again and recreate the Secret.

### With a GitHub Copilot subscription

Without a providers file, Vekil uses GitHub Copilot as its only upstream. Set
`COPILOT_GITHUB_TOKEN` in the Vekil Deployment from a Secret holding a GitHub
token for a user with Copilot access. Without a token, Vekil starts a
device-code login and prints the code and URL in its Pod logs:

```bash
kubectl -n vekil-system logs deploy/vekil
```

### Verify Vekil

Do not continue until readiness passes and the model you plan to use appears in
the model list. A gateway that is up but cannot reach its provider makes every
agent Task fail with an authentication error that looks like an Orka problem.

```bash
kubectl -n vekil-system port-forward svc/vekil 1337:1337 &
curl http://127.0.0.1:1337/readyz
curl http://127.0.0.1:1337/v1/models
kill %1
```

### Allow Orka to reach Vekil

If your cluster enforces NetworkPolicy and the `vekil-system` namespace
restricts ingress, allow traffic from Orka's auth proxy:

```bash
kubectl -n vekil-system apply -f - <<'YAML'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: allow-orka-provider-proxy
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: vekil
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: orka-system
          podSelector:
            matchLabels:
              orka.ai/network-role: provider-auth-proxy
      ports: [{protocol: TCP, port: 1337}]
YAML
```

Then continue to [Connect the gateway](#connect-the-gateway).

## Connect the gateway

The Helm chart leaves `providerProxy.enabled=false` until you configure it. Save
your connection settings in a values file, for example `model-access.yaml`:

```yaml title="model-access.yaml"
providerProxy:
  enabled: true
  upstreamBaseURL: http://vekil.vekil-system.svc:1337
```

That is all the chart needs when the gateway is a Service in your cluster. At
install time it reads the Service named in the URL and writes the NetworkPolicy
rule that lets Orka's proxy reach that Service's Pods on their listening port,
and nothing else. DNS access is included.

For a gateway outside the cluster, a Service whose target port is a name rather
than a number, or an offline render such as `helm template`, spell the rule out
instead. The egress port is the gateway Pod's listening port, which can differ
from its Service port:

```yaml
providerProxy:
  enabled: true
  upstreamBaseURL: http://vekil.vekil-system.svc:1337
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: vekil-system
          podSelector:
            matchLabels:
              app.kubernetes.io/name: vekil
      ports:
        - protocol: TCP
          port: 1337
```

The chart does not create resources in the gateway's namespace or change its
ingress policy, so allow ingress from Orka's namespace and Pods labeled
`orka.ai/network-role: provider-auth-proxy` yourself, as shown for Vekil above.

Apply the values to your release. The installed chart version keeps the upgrade
on the same release, and `--reuse-values` keeps your existing Secret and image
settings:

```bash
CHART_VERSION="$(helm get metadata orka -n orka-system -o yaml | awk '/^version:/ {print $2}')"
helm upgrade orka orka/orka --version "$CHART_VERSION" --namespace orka-system \
  --reuse-values --values model-access.yaml --wait
```

For a source installation, run from the same checkout and use its generated chart:

```bash
helm upgrade orka ./manifest_staging/charts/orka --namespace orka-system \
  --reuse-values --values model-access.yaml --wait
```

Check that the proxy is ready:

```bash
kubectl -n orka-system get deploy -l app.kubernetes.io/component=provider-auth-proxy
```

Now [run a coding agent](../getting-started.md#running-a-coding-agent). The
Agent's `model.name` must be a model ID your gateway lists.

Built-in coding agents cannot start without this connection. Creating a
Provider resource for AI-worker tasks does not configure the coding-agent gateway.

## Rotating the proxy token

The proxy reloads its mounted Secret every five seconds. To rotate without dropping
requests, keep the old token as `previous-token` and set `previous-token-valid-until`
to an absolute RFC3339 deadline. The overlap defaults to ten minutes and cannot
exceed 24 hours.

- When updating the proxy first, publish the new current token and old previous
  token, wait for reload, then roll the controller and runtime pools.
- When updating the controller first, pre-stage the new token as previous while
  current stays old. Verify it through the proxy, then swap the tokens and roll.

Remove the old token once every workload reports the new generation. If a token
file becomes unreadable or invalid, readiness and authenticated forwarding stop
until the files are valid again.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| Chart rejects `upstreamBaseURL` | Use an HTTP(S) URL without credentials, a query, or a fragment. |
| Chart says the upstream Service was not found | Install the gateway before enabling the proxy, or set `providerProxy.egress` explicitly; offline renders cannot look Services up. |
| Chart asks for `providerProxy.egress` | The upstream is not an in-cluster `<service>.<namespace>.svc` address, or its Service uses a named target port. Write the egress rule by hand. |
| Agent Task fails with an authentication error | Check the gateway's readiness endpoint and provider credentials first. It fails independently of Orka. |
| Prompt fails with `provider_rate_limited` | The provider refused the final model call for capacity. See [When a rate limit fails a prompt](#when-a-rate-limit-fails-a-prompt). |
| Model calls time out | Check gateway readiness, egress rules, and gateway ingress policy. |
| Model calls return 404 | Check that the model ID is listed by the gateway and that the upstream URL has no extra path. |
| Requests fail after token rotation | Check the overlap token and its expiry. |

See [Troubleshooting](troubleshooting.md) for other installation and runtime errors.
