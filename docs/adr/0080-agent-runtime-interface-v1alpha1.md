# 80. Orka Agent Runtime Interface v1alpha1: a published spec and conformance kit for external runtimes

Date: 2026-12-04

## Status

Proposed. This record changes no wire behaviour. It publishes the existing `orka.harness.v2` contract, as the current conformance suite accepts it, as a versioned spec called the Orka Agent Runtime Interface v1alpha1, with a schema, a standalone conformance kit, a compatibility policy and a reference runtime. It also extends the existing model-free end-to-end check of external `runtimeRef` dispatch with the refusals and with kit parity.

## Context

Orka talks to every agent runtime through one contract, `orka.harness.v2`:
- the four built-in RuntimePool profiles (Codex, Claude, Copilot and OpenCode);
- the layered AgentKit and Foundry images;
- external runtimes registered as an `AgentRuntime`.

The contract is HTTP plus bounded NDJSON streams:
- **Unauthenticated probes:** `/v2/health` and `/v2/capabilities`.
- **Authenticated control:** `/v2/status` and `/v2/drain`.
- **RuntimeSession operations:** create, prompt, lease, permission, cancel, workspace delta, publication finalization and delete.

Every mutation is bound to an exact fence: the runtime instance and supervisor boot, the controller epoch, and the session and prompt identity. Every mutation carries an operation capability signed with a registration-scoped secret. Status reads carry a separate status capability under the same secret, with its own audience and no fence, because status is how the controller first learns the fence.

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
  - Both sides decode strictly. The conformance suite and the v2 client reject unknown JSON fields (`DisallowUnknownFields` in `internal/harness/v2/conformance/check.go` and `internal/harness/v2/client.go`), so a field one side adds is a decode failure on the other, not something it ignores.
  - Optional extensions already exist in two forms:
    - **Requested by header.** Native-session limits (`X-Orka-Native-Session-Limits`) and operator access (`X-Orka-Operator-Access-Capability`) appear in `/v2/capabilities` only when the request asks for them, and the response carries `Vary` on those headers (`workers/acp/supervisor/server.go`; ADR 0066).
    - **Omitted unless configured.** Other optional fields, such as Foundry recovery and brokered tool approvals, are left out of the response unless the runtime is set up for them, so an older strict reader still decodes it (ADR 0066).
  - Nothing states which form a future addition must use.
- **The external path's model-free end-to-end check covers only success.**
  - The dispatcher's external path has thorough unit coverage, and `scripts/agent-runtime-e2e.sh` exercises runtimes with real providers.
  - `test/e2e/agentruntime_external_test.go` already registers the deterministic v2 fixture as an `AgentRuntime`, waits for current-generation conformance, and runs a read-intent `runtimeRef` Task to `Succeeded`. It runs model-free in the general Kind lane of `.github/workflows/test-e2e.yml`.
  - No cluster test covers the refusals, and nothing shows that a standalone conformance run reaches the controller's verdict.
- **The refusals are scattered.** Many Task and Agent features are refused for external runtimes, each in its own place:
  - in the route planner (`planAgentExecutionRoute` and `agentV2RuntimeUnsupportedReason` in `internal/controller/agent_execution_plan.go`): `Task.spec.execution.workspace`, `maxTurns`, `priorTaskRef`, `permissionDecisions: Requester`, toolboxes and skills, effective retries, autonomous coordination, custom resources and per-Task execution placement;
  - in Task and Agent validation (`validateRuntimeRefAgentTaskRestrictions` and `validateHarnessV2RuntimeRefAgentTaskRestrictions` in `internal/controller/task_controller.go`): Agent model, system prompt, skills and enabled tools, default tool, Bash and reasoning policy, per-Task `disallowedTools` and `allowBash`, and `secretRef` credential delivery;
  - in the registered tool policy (`validateAgentRuntimeCeilingForRegistration` and `buildAgentRuntimeMCPConfigurationWithRegistry`): a Task gets exactly the registration's tools, judged against the Agent's ceiling (ADR 0064);
  - in binding: connection-mode tools (`checkExternalConnectorTools`);
  - elsewhere: every RepositoryMonitor role, and a `trusted-non-governed` registration for a strict Task.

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

There is one source of truth for the protocol. The kit and the controller call the same package, and a test pins that both reach the same verdict on the same fixture. The promise is parity of the **protocol verdict for the same inputs and suite version**, not cluster admission. Passing the kit is necessary for registration but not sufficient, because registration also checks things a standalone run can't see (ADR 0064):
- the current authentication authority: the two auth Secrets resolve to distinct bytes, carry no surrounding whitespace, and are unchanged after the probe, and a rotated capability Secret forces a fresh deep probe;
- the dial: public addresses or same-namespace Service DNS only, pinned to verified, serving backends that belong to the last successful check;
- the physical owner: the controller epoch, and retirement evidence for every older enrolled boot before a new one is adopted.

The kit accepts any address the operator can reach and reports which of these it did not check.

### 4. Compatibility policy

- **Within `orka.harness.v2`:**
  - Required fields and semantics don't change.
  - Readers stay strict. Neither side ignores an unknown field; it rejects it.
  - **An unnegotiated response omits extension fields.** A new client explicitly requests the extensions it understands, with a request header per extension, and the runtime answers with `Vary` on those headers. A runtime that wasn't asked leaves the field out. Absence means unsupported. For a list-valued field, absent (not negotiated or unsupported) and explicitly empty (negotiated, none offered) are different answers.
  - No operation that requires an extension starts before discovery has shown it.
  - Native-session limits and operator access are the existing examples. Existing fields that are omitted unless configured, such as Foundry recovery and brokered tool approvals, keep working as they do, but the controller must be upgraded before a runtime is configured to advertise them. New extensions use the request form.
  - Each extension is tested in both upgrade directions: an old controller, which never asks, against a new runtime, and a new controller, asking and not asking, against both an old and a new runtime.
- **A breaking change** gets a new contract id (`orka.harness.v3`). The controller accepts both ids for at least one minor release before dropping the old one. A registration names exactly one id.
- **Skew fails closed, as today.**
  - An unknown contract id, a capability mismatch or a frozen-binding drift stops admission before any mutation.
  - Nothing falls back to a weaker mode.
- **The spec document versions separately from the wire id.**
  - `v1alpha1` may still be reorganized or clarified.
  - Any change to what conformance checks is listed in the release notes with the kit version that enforces it.

### 5. One eligibility table, fail-closed

The spec lists every Task and Agent feature with its status for external runtimes. In v1alpha1 everything that is refused today stays refused:

| Feature | External runtime |
| --- | --- |
| `Task.spec.execution.workspace` | refused |
| `spec.agentRuntime.permissionDecisions: Requester` | refused |
| `maxTurns`, `priorTaskRef` | refused (use `sessionRef`) |
| Effective retries (`retryPolicy.maxRetries` above 0) | refused |
| `Agent.spec.coordination.autonomous` | refused |
| Custom resource requests or limits on the Task or Agent | refused |
| Per-Task execution placement | refused |
| Toolboxes and skills on the Agent | refused |
| Agent model, system prompt and enabled Agent tools | refused (fixed by the registered profile) |
| Default tool, Bash and reasoning policy, or a non-default turn limit, on the Agent; per-Task `disallowedTools` and `allowBash` | refused |
| Task tools other than the registration's exact `mcpPolicy` allowlist | refused; the exposed set is judged against the Agent ceiling |
| `secretRef` credential delivery on the Task or Agent | refused |
| Connection-mode tools | refused |
| RepositoryMonitor reviewer, triager, researcher, planner, repairer and implementer roles | refused |
| Strict read or write Task on a `trusted-non-governed` registration | refused |

External runtimes stay refused for every RepositoryMonitor role in v1alpha1. Each refusal keeps its current check and message. A table-driven test runs every row, alone and in combination with an otherwise eligible Task, through the planner and the Task and Agent validators, and fails if a refusal exists in code that the table doesn't list or the reverse. Lifting any of them needs its own record that proves the guarantee the built-in path gives.

### 6. Security boundary, stated as spec

- **No credentials in the runtime.** A runtime receives safe tool schemas and operation-scoped authority. It never receives:
  - Tool or connector credentials;
  - Git read or publication credentials;
  - model provider keys held by Orka.

  The Workspace/Publisher does source clone and publication, and tool calls traverse the controller broker, bound to the session, prompt, lease and arguments digest.
- **Controller authentication, by call class.** Only `GET /v2/health` and `GET /v2/capabilities` are unauthenticated.
  - **Status** (`GET /v2/status`) needs the controller bearer token plus a status capability: audience `orka.harness.v2/status`, the profile digest, the runtime instance when the caller knows its target, an expiry and a single-use nonce. It carries no fence, operation identity or request digest, because status is how the controller first learns the supervisor-generated boot and instance (ADR 0066). A status capability never verifies as a mutation capability, or the reverse.
  - **Mutations** need the controller bearer token plus an operation capability bound to that operation: the exact fence, the operation identity, the request digest and an expiry. The capability authorizes only the operation it names.
- **Duplicates are classified, not refused, and never executed twice.** A runtime that claims duplicate-safe mutations (every strict registration does) answers an authorized exact resend of an operation identity with its recorded classification and receipt: `duplicate` with the original session, delta or finalization descriptor or deletion tombstone, `already_accepted` or `settled` with the original acceptance time and settlement for a prompt or its cancellation. It never runs the operation again or reconnects a prompt stream. Reusing an operation identity with a different request digest is a `digest_conflict`. After a session is deleted, its tombstone keeps answering exact replays until the controller has retired that session generation (ADR 0066).
- **The conformance kit tests the boundary as a hostile client.** It checks, as the suite does today, that each of these is refused:
  - status unauthenticated, with a wrong bearer token, or with a bearer token and no status capability;
  - a mutation unauthenticated, with a wrong bearer token, with no operation capability, or with an invalid one;
  - a stale runtime instance fence and a stale RuntimeSession generation (`410` `stale_fence`);
  - a prompt whose prompt-scoped broker authorization names a different prompt;
  - conflicting reuse of an operation identity (`digest_conflict`), for each mutation whose exact replay it checks.

  It also checks that exact replays of session creation, prompt admission before and after settlement, cancellation, workspace delta, publication finalization and deletion return the recorded classification and receipt, including the tombstone after deletion (`internal/harness/v2/conformance/replay.go`). v1alpha1 adds one negative the suite lacks today: a status capability presented as a mutation capability, and the reverse.
- **Strict governance is a claim the runtime must prove.** A registration that claims strict governance must pass every strict check. `trusted-non-governed` is an explicit operator escape hatch, and it never satisfies a strict Task.

### 7. A reference runtime and the model-free external dispatch check, extended

- **Reference runtime:** `cmd/orka-harness-v2-e2e-fixture` becomes the documented minimal reference runtime for adapter authors. The built-in supervisor (`workers/acp/supervisor`) stays the full reference. CI runs the conformance kit against the fixture on every change under `internal/harness/v2/**` or `cmd/orka-agent-runtime-conformance/**`.
- **Model-free Kind check:** `test/e2e/agentruntime_external_test.go` keeps its existing success path (register the fixture as a strict-governed `AgentRuntime`, wait for current-generation conformance, run a read-intent `runtimeRef` Task to `Succeeded`) in the general Kind lane, and doesn't duplicate it. It gains:
  - **Failure paths**, each failing closed with no runtime mutation:
    - an `execution.workspace` Task;
    - a strict Task on a `trusted-non-governed` registration;
    - rotating the operation-capability Secret without a new conformance pass.
  - **Kit parity:** the kit image runs against the same fixture Deployment with the registration's inputs, and its verdict matches the registration's conformance result for the same suite version.

## Options considered

- **Adopt A2A, ACP or an agent-serving API as the runtime contract.** Rejected. Each covers a different layer: a caller's view of a task, an agent session's payload, or invocation and health. None carries fencing, cancellation settlement, workspace deltas or a credential boundary, and Orka already uses ACP and A2A where they fit.
- **Rename the wire identifier to match the public name.** Rejected. It would invalidate every registration and frozen binding for no technical gain.
- **Keep the prose page as the spec.** Rejected. Implementers can't tell normative rules from operational advice, and the page has no version.
- **Publish a public Go module of wire types first.** Deferred. It's the larger change, and the JSON Schema plus the kit serve implementers in every language now.
- **Ship the conformance kit only as a Go test helper.** Rejected. That still requires importing Orka. The gateway's standalone command is the precedent.
- **Relax refusals as part of publishing.** Rejected. Publishing the interface and widening what external runtimes may do are separate decisions with separate proofs.
- **Let readers ignore unknown capability fields.** Rejected. Strict decoding is part of how skew fails closed, and every deployed controller already rejects unknown fields, so a runtime can't rely on being ignored. The request form gives the same additive path without weakening either reader.

## Consequences

- An implementer can validate payloads against a schema and run one container against their endpoint, without cloning Orka, and see the protocol verdict registration will reach for the same inputs and suite version. Registration still adds its cluster-side authority, dial and ownership checks.
- The schema and the kit are generated from, or call, the code that enforces the contract, so they can't drift silently.
- One more release image to maintain, and a longer external dispatch e2e spec.
- The eligibility table becomes something users can rely on, so lifting a refusal now also needs a spec change.
- Future v2 extensions use the request form, so a new runtime never sends an older controller a field it can't decode.

## Impact

- **API:** no CRD or field change. `AgentRuntime`, `Task` and `Agent` are unchanged, and every refusal keeps its current check and message.
- **Wire:** none. Publication describes `orka.harness.v2` as the current suite accepts it. The one new negative (cross-audience capabilities) tests an existing rule; a runtime that fails it was already accepting a capability for the wrong call class.
- **Config:** none for the controller or the chart. The kit reads a target file and Secret files or environment variables.
- **Deploy:** one new release image, `orka-agent-runtime-conformance`, digest-pinned with the other release images, and a generated `agent-runtime.schema.json` that `make verify-generated` keeps in step. The kit records the spec version, the suite version and the Orka version that built it.
- **Migration:** none. The new suite re-checks a registration on its next conformance pass. A runtime that fails the new negative loses `Ready` then, and the release notes name the check.
- **Rollback:** roll back the kit image with its spec version; a newer kit's report is not evidence for an older controller. Before downgrading a controller, stop runtimes from advertising any omitted-unless-configured extension the older controller can't decode. Request-form extensions need no step, because an older controller never asks for them.
