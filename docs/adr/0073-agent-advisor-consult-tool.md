# 73. An Agent consults an advisor model through a controller-owned `consult` tool

Date: 2026-12-04

## Status

Proposed. Covers #1495. Adds `spec.model.advisor` on Agents, a `consult` tool for native AI
Tasks and built-in ACP runtimes, a per-Task advisor ledger in the usage store, and a `role` on
usage observations. Relates to #159: the Model Router picks a Task's model up front, while this
record covers a fixed model escalating single questions during a Task. #159's pricing and budget
ledger will charge the usage records this produces.

## Context

An Agent uses one model for a whole Task. `spec.model.fallbacks` (`ModelFallback` in
`api/v1alpha1/agent_types.go`) switches model only when a call fails (`llm.FallbackProvider` in
`internal/llm/fallback.go`), and built-in ACP runtimes reject fallbacks outright
(`controller.validateACPAgentModelControls`). So an Agent author has to pick between a strong
model that costs more on routine work and a cheaper one that does worse on the steps that need
judgement: planning, a stuck debugging loop, a risky change.

Anthropic offers this pattern as a beta server-side tool (`advisor_20260301`). It is only on
Anthropic's own API and Claude Platform on AWS, not on Bedrock, Vertex, Microsoft Foundry or
OpenAI-compatible providers, and the Codex, Copilot and OpenCode runtimes have nothing like it.
The provider enforces its use and token caps, and the advisor's tokens come back folded into
the main response's usage.

Orka already has the pieces this can build on:

- The controller can call models itself. Chat builds providers from Provider objects in-process
  (`api.ChatHandler.wrapWithRetryAndFallback`, through `llm.NewProvider`), and the controller
  holds the Entra identities for keyless Providers
  ([ADR 0058](0058-keyless-azure-openai-providers.md)).
- Provider-use authorization and context-token model allowlists already walk an Agent's
  `providerRef` and every fallback (`api.agentProviderKeys`,
  `api.contextTokenTaskCreateFallbackProviderModels`,
  `v1alpha1.ProvidersFromAgentInAnotherNamespace`).
- Native AI workers already run some tools through the controller over the Task-authenticated
  internal API (`POST /internal/v1/tasks/:namespace/:taskName/connector-tools/:tool`,
  `api.InternalHandlers.ExecuteConnectorTool`).
- The ACP MCP broker runs controller-side tools for ACP runtimes with the Task's frozen
  authority, so their credentials never enter the runtime (`internal/controller/acp_mcp_broker.go`).
- Usage observations have caller-chosen IDs. The SQLite store accepts an identical replay of an
  ID and returns a conflict when an ID is reused with different content (`sqlite.recordUsage`).
- Usage a native worker reports through execution events always gets an ID prefixed with the
  Task UID (`usage` attribution in `internal/usage/attribution.go`).
- `ProviderInfo` has a `Capabilities` list, and the storage conformance suite requires a provider
  to meet the suite's `ContractRevision` (16 today). No adapter advertises a capability yet.

## Options

**Where the advisor call runs.**

1. *In the native worker,* as another provider slot next to the fallbacks. This is cheapest for
   native Tasks, but the advisor's key or relay slot reaches the worker Pod, limits live in worker
   memory and reset when a Job retries, and ACP still needs a second implementation.
2. *In the controller, for every runtime.* Native workers call a Task-scoped internal endpoint,
   and ACP runtimes reach the same service as a brokered MCP tool. There's one implementation and
   one ledger, no advisor credential in any Task Pod, and keyless Providers work for ACP Tasks too.
   The cost is a controller hop per consultation, which is small next to a strong model's latency.
3. *Provider-native passthrough* of Anthropic's `advisor_20260301`. This covers one vendor, is a
   beta, has caps the provider enforces rather than Orka, and returns usage that can't be told
   apart cleanly.

**How advisor usage is told apart.**

1. *A naming convention in `CounterID`*, for example an `advisor/` prefix. This needs no contract
   change, but reports and adapters would have to parse meaning out of an identifier.
2. *An explicit `role` on `UsageObservation`* that every adapter stores and returns, advertised
   as a capability. This is a small, backward-compatible contract revision.

**Where the per-Task limits are enforced.**

1. *In the tool schema only.* That isn't a limit: the model can ignore it.
2. *In a controller ledger kept in the usage store,* using the store's ID-reuse conflict to make
   each reservation atomic across controller replicas and restarts. The same records then feed
   usage reports.

## Decision

### API

`ModelConfig` gets an optional `advisor`:

```yaml
spec:
  model:
    advisor:
      providerRef: strong       # Provider in the Agent's namespace; required
      model: some-strong-model  # optional; the Provider's defaultModel if empty
      maxUses: 3                # per Task; 1 to 20; default 3
      maxTokens: 60000          # per Task, advisor input plus output; 1024 to 1000000; default 60000
```

The advisor's Provider is checked everywhere a fallback is: provider-use authorization on Agent
writes and Task admission, cross-namespace provider resolution, and context-token model
allowlists. An Agent whose advisor Provider the caller may not use is refused, exactly as a
fallback would be. Built-in ACP runtimes accept `advisor` even though they reject `fallbacks`.

### One controller-side advisor service

`internal/advisor` runs every consultation, for native and ACP Tasks alike (option 2).

- It builds the advisor provider from the Provider object through `llm.NewProvider`, as chat
  does, including keyless Providers through the controller's identities. Provider-use and
  Provider existence are checked again against live objects at call time.
- The advisor gets a fixed Orka advisory system prompt, the Agent's question and the context the
  Agent chose, and no tools. Its answer comes back as a tool result. It never takes a turn in the
  Task and doesn't see the Agent's system prompt or transcript unless the Agent puts them in
  `context`.
- The service bounds its own concurrency and refuses rather than queues when it's saturated.
- It never logs the question, the context or the advice.

### The `consult` tool

Arguments: `question` (required, at most 4,000 characters) and `context` (optional, at most
32,000 characters). The JSON Schema states these limits, and `Execute` and the server enforce
them again.

- **Native AI Tasks.** `consult` is a built-in tool, registered only when the Agent has an
  advisor. It calls `POST /internal/v1/tasks/:namespace/:taskName/advisor/consult` with the
  Task's worker credential, like the connector-tools endpoint. The Job gets no advisor key, Secret
  reference or relay slot.
- **Built-in ACP runtimes.** `consult` is a brokered MCP tool served by the controller. It's
  offered only when the Agent has an advisor, honours `disallowedTools`, and is read-only, so
  read-intent Tasks may use it.
- External `runtimeRef` runtimes don't get `consult` until their v2 dispatcher exists. They already
  fail closed.

### Limits

The controller enforces the limits with a ledger in the usage store (option 2).

- Before calling the advisor, the service reserves the next slot by recording a `started`
  observation with ID `advisor/<taskUID>/<n>/start` and `role: advisor`. Worker-reported usage
  IDs always start with the Task UID, so a worker can't write into the ledger's ID space.
- It refuses when `maxUses` slots exist, when slot `n-1` isn't terminal (one consultation in
  flight per Task), or when the remaining `maxTokens` can't cover a conservative estimate of the
  request. A store conflict on the slot ID means another replica took the slot: the service
  re-reads once and then refuses.
- The call's output cap is the smaller of 8,192 tokens and what remains after the input
  estimate. Actual usage settles the slot. Estimation error can overrun `maxTokens` by at most one
  call, and the next consultation is then refused.
- A failed, timed-out or cancelled call still uses its slot. The ledger is keyed by Task UID, so
  Job retries, ACP attempts and controller restarts share it. A replayed broker call is a new
  consultation.
- A refusal is a tool error the Agent can read, such as "advisor limit reached". It doesn't fail
  the Task.

### Usage and telemetry

- `UsageObservation` gets `role`: `""` for the Agent's own model, or `advisor`. Validation
  rejects any other value. The field is carried on the wire, `ContractRevision` rises from 16 to
  17, and adapters advertise the `usage.role.v1` capability. The SQLite store is the first
  provider to advertise a capability.
- Usage a worker reports through execution events has `role` cleared, so a Task can't move its
  own tokens into the advisor column.
- The advisor service refuses to run against a store that doesn't advertise `usage.role.v1`, so
  advisor tokens are never silently counted as the Agent's own.
- Usage reports show advisor calls and tokens separately from the Agent's own model, per Task
  and per model.
- Advisor model calls carry an `orka.model.role=advisor` attribute on their GenAI spans and token
  metrics. The tool call is an ordinary `execute_tool consult` span. Prompt and completion content
  capture stays off by default.

### Not decided here

- **Provider-native passthrough.** The service keeps an internal backend seam. A provider-native
  backend can be added later only if Orka can still enforce `maxUses` and `maxTokens` itself and
  record advisor usage separately, which Anthropic's beta tool doesn't allow today.
- **#159.** Advisor calls are ordinary usage observations with provider, model and role, so
  #159's pricing applies to them unchanged. Once #159's budget ledger lands, a consultation will
  reserve from the same Task allowance before it reserves its slot here.

## Consequences

- An Agent author can run routine work on a cheaper model and use a stronger one only for the
  questions the Agent escalates, with a hard per-Task ceiling on both count and tokens.
- The same advisor works for native AI Tasks and all four built-in ACP runtimes, including with
  keyless Providers, and no advisor credential enters a Task Pod.
- The Agent decides what context to send, so workspace content can reach a second Provider. That
  Provider passes the same authorization as the Agent's own Provider and its fallbacks, so this
  adds no egress an Agent author couldn't already configure.
- Limits are per Task. A coordinator that delegates to many children gives each child its own
  allowance until #159's subtree budget exists.
- Storage adapters outside this repository must store `role` and advertise `usage.role.v1`
  before advisors work against them. Until then `consult` fails closed, and the conformance
  suite's revision check flags the adapter.
- Every consultation adds a controller round trip, and the controller now makes model calls on
  behalf of running Tasks.
