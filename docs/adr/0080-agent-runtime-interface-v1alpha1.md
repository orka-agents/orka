# 80. Orka Agent Runtime Interface v1alpha1: a published spec and conformance kit for external runtimes

Date: 2026-12-04

## Status

Proposed. This record changes no wire behaviour. It publishes the existing `orka.harness.v2` contract as a versioned spec, called the Orka Agent Runtime Interface v1alpha1, with a schema, a standalone conformance kit, a compatibility policy and a reference runtime. It also adds a model-free end-to-end check of external `runtimeRef` dispatch.

## Context

Orka talks to every agent runtime through one contract, `orka.harness.v2`:
- the four built-in RuntimePool profiles (Codex, Claude, Copilot and OpenCode);
- the layered AgentKit and Foundry images;
- external runtimes registered as an `AgentRuntime`.

The contract is HTTP plus bounded NDJSON streams:
- **Unauthenticated probes:** `/v2/health` and `/v2/capabilities`.
- **Authenticated control:** `/v2/status` and `/v2/drain`.
- **RuntimeSession operations:** create, prompt, lease, permission, cancel, workspace delta, publication finalization and delete.

Every mutation is bound to an exact fence: the runtime instance and supervisor boot, the controller epoch, and the session and prompt identity. Every mutation carries an operation capability signed with a registration-scoped secret.

External dispatch already works. `planAgentExecutionRoute` (`internal/controller/agent_execution_plan.go`) routes a Task whose Agent names `spec.runtime.runtimeRef` to the external path only when the registration meets all of these:
- it uses `orka.harness.v2`;
- it is Ready for its current generation;
- it has an exact observed instance and profile;
- its profile's workspace intent matches the Task;
- it claims and passed strict workspace governance (`externalAgentRuntimeConformanceError`).

The ACP dispatcher then freezes the endpoint, the authentication authority, the profile, the instance and the controller epoch into the execution binding. Any later drift fails closed before the next runtime mutation (`internal/controller/acp_dispatcher.go`, covered by `internal/controller/acp_external_runtime_dispatch_test.go`).

What an outside implementer gets today is weaker than what Orka enforces:
- **The spec is prose in a how-to page.** `website/docs/development/agent-runtime-adapter-contract.md` mixes normative rules with rationale and operations. It has no version of its own.
- **The types are internal.** The request, response and event types live in `internal/harness/v2`, which other Go modules can't import, and there is no language-neutral schema.
- **Conformance runs only inside Orka.**
  - The suite in `internal/harness/v2/conformance` (`conformance.Check`) runs in the AgentRuntime controller on every registration generation (`checkAgentRuntimeV2Conformance` in `internal/controller/agent_runtime_controller.go`).
  - `website/docs/guides/bring-your-own-agent-runtime.md` tells authors to run it from that package, which only works inside the Orka repository.
  - The gateway already has the standalone form this lacks: `cmd/orka-gateway-conformance`.
- **Compatibility is implicit.**
  - The registration enum admits exactly `orka.harness.v2`, and skew fails closed.
  - The one optional extension, Foundry boot retirement, is default-off and advertised in capabilities. Nothing states that this is the rule for future additions.
- **The external path has no model-free end-to-end check.**
  - The dispatcher's external path has thorough unit coverage.
  - `scripts/agent-runtime-e2e.sh` exercises runtimes with real providers.
  - No model-free lane registers a runtime as an `AgentRuntime`, waits for conformance, and runs a `runtimeRef` Task to completion in a cluster.
- **The refusals are scattered.** Several Task features are refused for external runtimes, each in its own place:
  - `Task.spec.execution.workspace`;
  - `permissionDecisions: requester`;
  - `maxTurns` and `priorTaskRef`;
  - toolboxes and skills;
  - connection-mode tools (`checkExternalConnectorTools`);
  - every RepositoryMonitor role;
  - a `trusted-non-governed` registration for a strict Task.

  An implementer can't see the whole list in one place.

## Decision

### 1. Orka Agent Runtime Interface v1alpha1 is a versioned, normative document for `orka.harness.v2`

For v1alpha1 the spec lives in this repository at `docs/spec/agent-runtime/v1alpha1/`, with the document at `docs/spec/agent-runtime/v1alpha1/spec.md` and an index at `docs/spec/agent-runtime/README.md`. It changes in the same pull request as the code that enforces it.
- **Name.** The public name is the **Orka Agent Runtime Interface**, after the `AgentRuntime` resource that registers an external runtime and next to `RuntimePool` and `RuntimeSession`. Its document version is `v1alpha1`.
  - "Harness v2" stays only as the wire identifier, `orka.harness.v2`. That string is already in the `AgentRuntime` contract enum, `/v2/capabilities`, the canonical runtime-profile digest and every frozen execution binding, so renaming it would break every registration for no technical gain.
  - Prose, docs and the spec say "Orka Agent Runtime Interface", always spelled out in full. "Harness" remains the name of the v1/v2 migration history (ADRs 0016–0018) and of `orka.harness.v2`.
  - Paths, commands and identifiers use `agent-runtime`.
  - A future breaking contract gets a new identifier in its own record (section 4).
- **Content:** the document uses MUST, SHOULD and MAY, and covers:
  - endpoints and methods;
  - the request identity and fencing rules;
  - operation and status capabilities;
  - event-stream bounds;
  - cancellation and deletion settlement;
  - workspace-delta and publication-finalization semantics;
  - the workspace-governance claims and what each one obliges;
  - the security boundary (below);
  - the eligibility table (section 5).
- **Existing pages:** `agent-runtime-adapter-contract.md` keeps its operational content and links to the spec for the normative rules.

### 1a. Scope: lifecycle and control, next to the protocols that already exist

The Orka Agent Runtime Interface covers what passes between the Orka controller and a runtime that hosts agent sessions:
- admission and drain;
- session creation and deletion inside a runtime instance or pool;
- exact fencing against stale controllers and runtime boots;
- prompt leases;
- cancellation settlement;
- workspace deltas and clean-room publication;
- the credential boundary;
- recovery.

It doesn't define what an agent says, how clients reach an agent, or how tools are described. Those already have open protocols, and Orka uses them at their own layers:
- **Inside a session, the Agent Client Protocol (ACP).** The runtime speaks ACP to the agent process it hosts (`acpProfile: acp.v1` in the runtime profile), and the v2 event stream carries mapped ACP session updates. The spec references ACP for the session payload and doesn't redefine it. This "ACP" is the editor-to-agent protocol at agentclientprotocol.com, not the earlier Agent Communication Protocol, which has since joined A2A.
- **At the edge, A2A.** Clients and other agents reach Orka Agents through gateways, including an A2A gateway adapter. A2A's task model (submitted, working, input-required, terminal states) describes one agent's work as seen by a caller. The Orka Agent Runtime Interface sits underneath it, and a runtime never needs to speak A2A to Orka.
- **For tools, MCP.** Tools reach the runtime through the controller's MCP broker, with Orka-held credentials. The spec only states the binding rules for that broker path.

Hosting contracts such as a container's `/invocations` and `/ping` pair, and agent-serving APIs built on threads and runs, cover a subset of this layer: invoke, health and a session identifier. They have no fencing, no duplicate-safe mutation identity, no cancellation settlement, no workspace or publication semantics and no credential boundary. The Orka Agent Runtime Interface doesn't adopt or wrap them in v1alpha1. An adapter from such a contract to this interface is possible later, as a runtime implementation that passes conformance.

### 2. A language-neutral schema generated from the Go types

A generator under `cmd/build/agent-runtime-schema` emits `docs/spec/agent-runtime/v1alpha1/agent-runtime.schema.json` from the `internal/harness/v2` wire types, using `github.com/google/jsonschema-go`, which is already a direct dependency.
- **Drift check:** `make generate` runs the generator, so `make verify-generated` fails on drift.
- **Fixture check:** a test validates the conformance fixture's real payloads against the schema with `github.com/santhosh-tekuri/jsonschema/v6`, which is also already a dependency.

A public Go types module, in the manner of `pkg/storage`, is deferred to a later version. Moving the wire types out of `internal/` touches most of the dispatcher and the supervisor, and the schema already gives implementers in every language something to validate against.

### 3. A standalone conformance kit: `orka-agent-runtime-conformance`

A new command, `cmd/orka-agent-runtime-conformance`, runs the same `conformance.Check` the controller runs, with the lifecycle probe on, against a runtime the implementer points it at.
- **Configuration:** it reads a target file with the same fields an `AgentRuntime` registration pins: endpoint, profile, limits, drain and publication-finalization support, and governance claims.
- **Secrets:** it takes the controller bearer token and the operation-capability secret from files or environment variables, never from flags.
- **Output:**
  - a report in `orka.agentRuntime.conformanceReport.v1alpha1` JSON, stating the spec version, the Orka version that built the kit, each check's result and the observed capabilities;
  - a non-zero exit code on any failure.
- **Image:** the same command ships as a release image, `orka-agent-runtime-conformance`, digest-pinned with the other release images.

There is one source of truth. The kit and the controller call the same package, and a test pins that both reach the same verdict on the same fixture. A runtime that passes the kit passes registration, unless the cluster's network rules differ: the controller still requires public or pinned backend addresses, and the kit accepts any address the operator can reach.

### 4. Compatibility policy

- **Within `orka.harness.v2`:**
  - Required fields and semantics don't change.
  - New behaviour arrives only as an optional capability that the runtime advertises in `/v2/capabilities` and the operator opts into. A controller that doesn't know the capability ignores it.
  - Foundry boot retirement is the existing example.
- **A breaking change** gets a new contract id (`orka.harness.v3`). The controller accepts both ids for at least one minor release before dropping the old one. A registration names exactly one id.
- **Skew fails closed, as today.**
  - An unknown contract id, a capability mismatch or a frozen-binding drift stops admission before any mutation.
  - Nothing falls back to a weaker mode.
- **The spec document versions separately from the wire id.**
  - `v1alpha1` may still be reorganized or clarified.
  - Any change to what conformance checks is listed in the release notes with the kit version that enforces it.

### 5. One eligibility table, fail-closed

The spec lists every Task feature with its status for external runtimes. In v1alpha1 everything that is refused today stays refused:

| Feature | External runtime |
| --- | --- |
| `Task.spec.execution.workspace` | refused |
| `spec.agentRuntime.permissionDecisions: requester` | refused |
| `maxTurns`, `priorTaskRef` | refused (use `sessionRef`) |
| Toolboxes and skills on the Agent | refused |
| Connection-mode tools | refused |
| RepositoryMonitor reviewer, triager, researcher, planner, repairer and implementer roles | refused |
| Strict read or write Task on a `trusted-non-governed` registration | refused |

External runtimes stay refused for every RepositoryMonitor role in v1alpha1. Each refusal keeps its current check and message. Lifting any of them needs its own record that proves the guarantee the built-in path gives.

### 6. Security boundary, stated as spec

- **No credentials in the runtime.** A runtime receives safe tool schemas and operation-scoped authority. It never receives:
  - Tool or connector credentials;
  - Git read or publication credentials;
  - model provider keys held by Orka.

  The Workspace/Publisher does source clone and publication, and tool calls traverse the controller broker, bound to the session, prompt, lease and arguments digest.
- **Controller authentication on every v2 status and mutation call:**
  - the controller bearer token plus an operation capability bound to the exact fence, operation identity, request digest and expiry;
  - status uses its own capability audience, `orka.harness.v2/status`.

  Only `GET /v2/health` and `GET /v2/capabilities` are unauthenticated.
- **The conformance kit tests the boundary as a hostile client.** It sends unauthenticated, wrong-audience, stale-fence and replayed mutations, and expects each to be refused.
- **Strict governance is a claim the runtime must prove.** A registration that claims strict governance must pass every strict check. `trusted-non-governed` is an explicit operator escape hatch, and it never satisfies a strict Task.

### 7. A reference runtime and a model-free external dispatch lane

- **Reference runtime:** `cmd/orka-harness-v2-e2e-fixture` becomes the documented minimal reference runtime for adapter authors. The built-in supervisor (`workers/acp/supervisor`) stays the full reference. CI runs the conformance kit against the fixture on every change under `internal/harness/v2/**` or `cmd/orka-agent-runtime-conformance/**`.
- **Model-free Kind lane:** a new lane runs the external path end to end with no model access.
  - **Success path:** it registers the fixture as a strict-governed `AgentRuntime`, waits for `status.ready`, and runs a read-intent `runtimeRef` Task to `Succeeded`.
  - **Failure paths:** it checks that each of these fails closed, with no runtime mutation:
    - an `execution.workspace` Task;
    - a strict Task on a `trusted-non-governed` registration;
    - rotating the operation-capability Secret without a new conformance pass.

## Options considered

- **Adopt A2A, ACP or an agent-serving API as the runtime contract.** Rejected. Each covers a different layer: a caller's view of a task, an agent session's payload, or invocation and health. None carries fencing, cancellation settlement, workspace deltas or a credential boundary, and Orka already uses ACP and A2A where they fit.
- **Rename the wire identifier to match the public name.** Rejected. It would invalidate every registration and frozen binding for no technical gain.
- **Keep the prose page as the spec.** Rejected. Implementers can't tell normative rules from operational advice, and the page has no version.
- **Publish a public Go module of wire types first.** Deferred. It's the larger change, and the JSON Schema plus the kit serve implementers in every language now.
- **Ship the conformance kit only as a Go test helper.** Rejected. That still requires importing Orka. The gateway's standalone command is the precedent.
- **Relax refusals as part of publishing.** Rejected. Publishing the interface and widening what external runtimes may do are separate decisions with separate proofs.

## Consequences

- An implementer can validate payloads against a schema and run one container against their endpoint, without cloning Orka, and see the exact result registration will reach.
- The schema and the kit are generated from, or call, the code that enforces the contract, so they can't drift silently.
- One more release image and one more CI lane to maintain.
- The eligibility table becomes something users can rely on, so lifting a refusal now also needs a spec change.
