# 85. Give agent Tasks leased, isolated environments from out-of-tree providers

Date: 2026-12-10

## Status

Proposed. This record adds **environments**: side resources a Task claims for a bounded time, such as a Kubernetes API, a database, a preview deployment, a VM or an accelerator. Out-of-tree providers provision them behind one contract, and Orka core admits, leases, delivers, audits and reclaims them. It is opt-in: an installation that doesn't enable the environments API behaves exactly as before.

It lands in slices (see Slices). The first two ship together behind `--enable-environments`: the API, admission, leases, teardown, the core isolation checks and audit with a development fake provider, then delivery to agent sessions on dedicated runtimes. Consumer groups, monitor and Agent policy, delivery to container Tasks, mid-task requests, brokered delivery and spend follow.

- It decides the provider-neutral contract that [#1069](https://github.com/orka-agents/orka/issues/1069) needs. AKS becomes an out-of-tree provider behind it, instead of AKS-specific kinds in core.
- It defines three optional provider capabilities, `deploy-revision`, `observe` and `reset`, for consumers that run a change in an environment and keep evidence of what they saw. A later record decides that consumer, runtime verification, on top of this one.
- It adds no readiness gate and no storage `ContractRevision` change.

What it amends is listed under "What this amends". The questions it leaves open are listed at the end.

## Context

### What a Task can't do today

An implement or repair Task can run unit tests in its workspace. It has no supported way to get an isolated Kubernetes API, a database with a migration applied, or a deployment of the change it is working on, and no way to give one back. Handing an agent a standing credential instead gives no lease, no budget, no cleanup and no audit. [#1069](https://github.com/orka-agents/orka/issues/1069) records a run in which an agent created a cluster itself through the Azure CLI forwarding gateway: every write waited for a person, the waits used the agent's turn budget, and cost and deletion were left to the model.

Several open items need the same primitive, and none of them is the general contract:

- [#1069](https://github.com/orka-agents/orka/issues/1069): throwaway AKS clusters for validating Kubernetes projects, with an admin class and a per-run claim, and the AKS backend in the controller. Its consumer is a container validation Task, which this record serves only from the container slice on.
- [#1170](https://github.com/orka-agents/orka/issues/1170): try each release in a disposable, operator-configured environment.
- [#542](https://github.com/orka-agents/orka/issues/542) and [#962](https://github.com/orka-agents/orka/pull/962): verify reports and patches with evidence. Full-cluster and external-service environments are tracked separately, and `requiredEvidenceScope: application-runtime` fails closed until they exist.
- [#115](https://github.com/orka-agents/orka/issues/115), [#914](https://github.com/orka-agents/orka/issues/914) and [#920](https://github.com/orka-agents/orka/issues/920): browser automation, which needs something to point the browser at.

[#1067](https://github.com/orka-agents/orka/issues/1067)'s macOS VM is related but different: it hosts the agent itself, one VM per RuntimeSession behind an external `AgentRuntime`, so it is an execution-runtime concern, not an environment.

### What exists on main

| Area | Where | What it means here |
| --- | --- | --- |
| Execution workspaces: provider, class, pool and workspace; one writer per field; `use` authorization; functionally immutable classes; out-of-process adapters | [ADR 0021](0021-execution-workspace-domain-and-ownership.md), [ADR 0022](0022-workspace-crd-control-plane-and-agent-data-plane.md), [ADR 0015](0015-provider-versioning-draining-pools-and-services.md); the providers now run as separate Deployments from [orka-workspace](https://github.com/orka-agents/orka-workspace) | The pattern to copy. The kinds don't fit: an `ExecutionWorkspaceProvider` is Ready only when it requires and advertises the `workspace.orka.ai/v1` data-plane contract (`internal/controller/execution_workspace_provider_controller.go`), and a workspace is where the agent runs, with attachments and a runtime workload. |
| Class freeze, profile hash, fail-closed adoption | [ADR 0026](0026-acp-class-backed-execution-workspaces.md) | Freeze class UID, generation and profile hash into each claim. |
| Retention bounds, UID-fenced expiry, metric labels without names | [ADR 0029](0029-acp-workspace-retention.md) | Same rules for leases. |
| One installation watches one namespace | `--watch-namespace` is required (`cmd/main.go`) | Tasks, classes and the Secrets workers can reach all live in that namespace. A cluster-scoped pool shared by two installations would have two admitters. |
| Worker identities reach widely inside the watched namespace | `config/rbac/worker_role.yaml`: `ai-worker-role` gets Secrets and creates and deletes NetworkPolicies; it and `vendor-worker-role` list Pods, read Pod logs and port-forward to Pods | A credential in that namespace, in a Pod's logs or behind a Pod's port, is within reach of other Tasks' agents, and a per-Task NetworkPolicy there can be widened by them. |
| Runtime egress is compiled per RuntimePool workload; shared pools hold up to 10 sessions | `internal/controller/runtime_pool_external_egress.go`; `DefaultRuntimePoolMaxResidentSessions` (`api/v1alpha1/runtime_pool_types.go`) | Only dedicated single-session `acp-ws-*` pools ([ADR 0024](0024-acp-execution-workspace-runtime-pools.md)) can take per-Task egress. |
| A workload's network permissions are either a NetworkPolicy spec or a host-name egress allowlist, never both; allowlist rules take host names only; both belong to the immutable workload request | `WorkloadRequest.runtime.networkPolicy` and `.egress` in the pinned `orka-workspace` module (`api/v1alpha1/workload_types.go`, `runtime_egress_types.go`) | Only NetworkPolicy-shaped workloads can be held to addresses core has checked, and egress granted to a running workload can't be withdrawn from it. |
| Job-based Tasks get only proxy variables; a per-Task NetworkPolicy exists only for monitor validation Tasks | `internal/controller/job_builder.go`; `internal/controller/repositorymonitor_validation_runtime.go` | Jobs have no per-Task egress control to build on. |
| Parked turns with wait kinds `Approval`, `Tasks` and `Timer`, on Tasks with an appending `sessionRef` | [ADR 0041](0041-data-only-parked-turns.md); `api/v1alpha1/task_wait_types.go` | Mid-task requests need Session-scoped delivery. |
| Agent ceilings as a gate before binding, decoded strictly | [ADR 0048](0048-agent-runtime-ceilings.md); [#1035](https://github.com/orka-agents/orka/issues/1035) records that an older controller can't list Agents once one sets a ceiling field it doesn't know | An environments ceiling needs [#1035](https://github.com/orka-agents/orka/issues/1035) first. |
| Task admission: namespace and child slots in controller-only ledger Leases, written by compare-and-swap | `TaskReconciler.handlePending`, `task_admission_slots.go`; [ADR 0063](0063-code-comment-decisions-round-1.md), "Task admission ledgers are controller-only" | Task reconciles run in parallel, so admission stays exact only through such a ledger. |
| Token budgets in `handlePending`, with a controller-only Lease ledger and one queue order per namespace | ADR 0079, proposed in [#1533](https://github.com/orka-agents/orka/pull/1533); money limits are its phase 2, after [#159](https://github.com/orka-agents/orka/issues/159) | One Pending gate for both, and the meter environments need for spend. |
| Task provenance admission and workspace-class use admission are opt-in; the workspace provider API refuses to start without both | `validateWorkspaceProviderSecurityConfig` (`cmd/main.go`); `internal/admission/task_provenance.go`; `internal/admission/workspace_class_use.go` | The precedent for a feature whose authorization depends on admission. Provenance admission reserves the requester stamp on create and freezes a RepositoryMonitor or RepositoryScan controller owner reference after create, but doesn't stop a direct create from setting one. |
| Who is checked for `use` | `authorizeKubernetesTaskCreate` (`internal/api/kubernetes_task_authorization.go`) checks the person for API creates; brokered `delegate_task` creates children with the controller's client (`internal/tools/delegate_task.go`) | Admission alone sees the controller for brokered children. |
| Teardown inside a Task finalizer can wedge Task deletion | [#1585](https://github.com/orka-agents/orka/issues/1585) | Environment teardown never runs there. |
| Optional storage families are announced through `ProviderInfo.Capabilities`; execution event types are a closed vocabulary | [ADR 0067](0067-code-comment-decisions-storage.md), "Optional storage families are detected, not assumed"; `pkg/storage/v1/execution_event_vocabulary.go` | A durable audit record needs an optional family, not new event types that older adapters would reject. |
| Harness v2 capabilities, read from a running supervisor; an exact-value redactor in the ACP supervisor | `CapabilitiesResponse` (`internal/harness/v2/protocol.go`); `workers/acp/supervisor/live_redaction.go` | A runtime that can take environment files says so there once it runs, and the supervisor can redact what it delivered. Job Pod logs have no such redactor. |
| Ordering by priority class; an emergency stop | [#1685](https://github.com/orka-agents/orka/issues/1685) and [#1687](https://github.com/orka-agents/orka/issues/1687); [#1671](https://github.com/orka-agents/orka/issues/1671) | Fairness lines up with the first, holds reach environments through the second. Neither is on main yet. |
| Just-in-time grants | [#1663](https://github.com/orka-agents/orka/issues/1663) | The approval path for classes that need one. |

No prior record covers environments as a general contract. The closest are [#1069](https://github.com/orka-agents/orka/issues/1069)'s proposed AKS kinds and the execution-workspace domain.

### What other systems do

- **A template plus a small claim.** agent-sandbox (`SandboxTemplate` and `SandboxClaim`), Crossplane, Cluster API and DRA all split an operator template from a consumer request, and consumers override only what policy allows.
- **Isolation comes from the template, not the API.** Hosted sandboxes that document safety for untrusted code use a kernel boundary: gVisor, a microVM or a VM per task. vcluster [documents](https://www.vcluster.com/docs/vcluster/introduction/architecture) shared nodes as not a security boundary for untrusted tenants, and its open [#4272](https://github.com/loft-sh/vcluster/issues/4272) shows a Pod bypassing node placement with `spec.nodeName`.
- **Short default lifetimes with a mandatory maximum,** and an explicit action at timeout. A silent kill on timeout is a reported pitfall.
- **At the limit, hosted sandboxes reject** with 429 and `Retry-After`. Kueue queues instead, with nominal quota per queue, borrowing of idle quota, and [Admission Fair Sharing](https://kueue.sigs.k8s.io/docs/concepts/fair_sharing/) by decayed historical usage. Its open issues are about fairness without memory ([#9734](https://github.com/kubernetes-sigs/kueue/issues/9734)), starvation ([#754](https://github.com/kubernetes-sigs/kueue/issues/754)) and preemption loops ([#17525](https://github.com/kubernetes-sigs/kueue/issues/17525)). Kueue preempts plain Pods by deleting them, which would destroy a stateful environment.
- **Spend.** Capacity caps sit beside budgets everywhere. One envelope across model use and environments has a single precedent among the products surveyed, so it is a judgement here, not a finding.

## Decision

### Summary

| # | Decision |
| --- | --- |
| D1 | New kinds in `environment.orka.ai/v1alpha1`, in a separate Go module at `pkg/environment` in this repository, like `pkg/storage`. Pools are namespaced, so each pool has one admitter. |
| D2 | A Task gets an environment only by naming a class. Pre-declared claims are admitted with the Task. Mid-task requests will go through parked turns, once Session-scoped delivery exists. Approval-required classes fail closed until [#1663](https://github.com/orka-agents/orka/issues/1663) defines an environment grant. Until Session scope exists, a Task with environments can't park, run on a schedule or join a Session. The feature refuses to start without the admission it depends on. |
| D3 | Two layers: capacity and fairness on pools here, and money in the generic micro-USD budget of ADR 0079's phase 2, fed by an environment meter this record defines. If that phase is accepted without it, a sibling budget in the same unit takes its place. Until then there is no money bound, and a priced pool must cap its hours over a rolling day. |
| D4 | One Pending gate: preflight, holds, room checks, slots, reservations, then waiting for Ready. Every reservation, release and settlement is one compare-and-swap write to one controller-only ledger per installation. |
| D5 | Overrun: bounded waits that fail with typed reasons; leases that cover the Task by default, never extend themselves, and end the Task's session with notice if they run out first; borrowed capacity reclaimed with notice; no other preemption. |
| D6 | Teardown runs in the claim's own finalizer and controller with per-claim backoff. A stalled teardown keeps its capacity. Abandon is an explicit, audited assertion by a person holding a dedicated verb, and works without the controller for released and deleted claims. An adapter treats a claim being deleted as released. |
| D7 | Guaranteed quota per admin-defined consumer group with borrowing, ordered by priority class where [#1685](https://github.com/orka-agents/orka/issues/1685) sets one and by decayed usage, without preemption. Membership comes only from attributes Orka vouches for. |
| D8 | A set is admitted whole or not at all, and nothing is held while it waits. A Task whose coordination tree already holds claims never queues for more. |
| D9 | Credentials never enter the watched namespace. The first delivery target is agent sessions on dedicated, Task-scoped runtimes whose egress is a NetworkPolicy pinned to checked addresses that either serve only the claim or refuse every credential but its own. A brokered tool call or agent-originated write that contains a delivered value is refused. Releasing a claim ends the session that could reach it. Container Tasks get environments only once their Jobs run where no worker identity reaches. |
| D10 | Isolation has three declared axes over every component the agent can send input to. The default allows no host exposure and no shared kernel between claims. An admin policy may widen it, overlapping policies intersect, and host exposure also needs a controller flag. Core checks endpoint addresses against a positive allowlist and a fixed denylist, and verifies what else it can. |
| D11 | Children get a subset of their parent's environment policy, with the claim count conserved across the tree. Monitor policy is per role, checked by class-use admission on monitor writes and frozen per review. Offline validation gets no environments. |
| D12 | One audit record per claim, in an optional storage family behind a capability, written before the claim is provisioned. Without it, environments aren't admitted. |

### 1. Kinds and module (D1)

**Options.**

| Option | For | Against |
| --- | --- | --- |
| A. A mode of `ExecutionWorkspace` | One domain | A workspace is where the agent runs. Its provider must serve the `workspace.orka.ai/v1` data-plane contract, its workloads are runtime requests with attachment epochs, and it has no leases, fairness or isolation axes. Every field would become optional per mode. |
| B. New kinds in the `orka-workspace` module | Reuses its SDK and conformance harness | Orka pins that module for the RuntimePool path, so every environment change would force a workspace release that path depends on. Its SDK is shaped around allocations, instances and runtime evidence, which environments don't have. |
| C. A new repository for the contract | Clean boundary, own release cadence | Every slice changes the types and core admission together, so each would be two pull requests in two repositories plus a version bump, while the API is still `v1alpha1`. |
| D. Types in the root `api/v1alpha1` | Simplest for core | Out-of-tree adapters would import the root module and its dependency graph to read a claim. |
| **E. New kinds in `environment.orka.ai/v1alpha1`, in a separate Go module at `pkg/environment` in this repository (chosen)** | Types, core admission and generated CRDs change in one pull request. Adapters import a small module without `internal/`. `pkg/storage` already works this way for out-of-tree storage adapters. | Adapters follow module tags from this repository (`pkg/environment/vX.Y.Z`), not a repository of their own. |

**Chosen: E.** The module holds the API types and CRD markers, a small adapter SDK (claim filtering, status helpers, the connection Secret format) and the conformance suites. It imports neither the root module nor `internal/`, and a check in `make lint` enforces that. CRDs are generated into `config/crd` with the rest. If the contract later needs a release cadence of its own, it can move to its own repository; the group and kinds don't change.

**Kinds.**

| Kind | Scope | Owner | What it is |
| --- | --- | --- | --- |
| `EnvironmentProvider` | cluster | operator | One adapter installation. Spec: immutable `controllerName` and `serviceAccountRef`; `lifecycleState` (`Active`, `Draining`, `Disabled`, as in ADR 0015); `allowedNamespaceSelector`, the namespaces whose pools may bind it; `credentialNamespaces`, each bound to the one watched namespace whose pools may use it (section 8); `endpointCIDRs`, the only addresses its endpoints may resolve to; and `hostNamespacePrefix`, under which the adapter creates one namespace per claim for anything it runs on the hosting cluster (section 9). The adapter writes heartbeat, features and a conformance report. Core writes nothing on it except a finalizer per installation. |
| `EnvironmentPool` | namespaced | operator | Capacity on one provider for one installation: `providerRef`, `credentialNamespace` (section 8), `capacity` (`maxConcurrent`, `cpu`, `memory`, `gpu`), `dailyLimit.environmentHours` (required when any class on the pool has a non-zero cost), optional `consumerGroups`. Core records the provider's readiness, as this installation sees it, in pool status. |
| `EnvironmentClass` | namespaced | operator, functionally immutable | What a Task may claim: pool, provider parameters, `kind`, isolation, size, cost, lease bounds, `provisionTimeout`, endpoint host pattern and `endpointAddressing` (`Dedicated`, `Authenticated` or `Shared`, section 8), the environment's own egress, credential delivery and TTL, `requiredFeatures`, and `approval`. |
| `EnvironmentClaim` | namespaced | core (spec, core status), adapter (`status.provider`) | One leased environment for one Task. Created only by the controller. |
| `EnvironmentIsolationPolicy` | cluster | cluster admin | Which isolation values a namespace may use, and whether environments there may have egress of their own (section 9). |

**Why pools are namespaced.** An installation watches one namespace and runs one admitter. A cluster-scoped pool shared by two installations would have two leaders admitting against one capacity, with no fence between them. Providers stay cluster-scoped, as `ExecutionWorkspaceProvider` is, so one adapter can serve several installations. A pool may bind a provider only from a namespace its `allowedNamespaceSelector` matches, so an installation can't point its pools at a paid backend the cluster admin didn't offer it. Each installation sizes its own pools, keeps its own view of provider readiness in its pool status, and holds its own finalizer on the provider, named from its watched namespace, so one installation can't lift protection another still needs. The provider's own limits show up as provisioning failures, never as admitted capacity.

**One writer per field.** ValidatingAdmissionPolicies enforce it:

- Only the controller may create claims and write their spec and core status. `spec.desiredState` only moves forward, `Pending` to `Ready` to `Released`, by a CEL transition rule, so a stale leader can't bring a released claim back.
- Only the controller, or a person holding the `abandon` verb on a claim that qualifies (section 5), may remove the `environment.orka.ai/teardown` finalizer.
- Only the provider's registered `serviceAccountRef` may write a claim's `status.provider` or the provider's status, as the shared workspace contract does for its providers.
- Operators write providers, pools, classes and isolation policies. Orka ships admin and viewer roles for them and leaves them out of the API editor role, so a caller who can create Tasks can't change what bounds them.

**The claim** (abridged):

```yaml
apiVersion: environment.orka.ai/v1alpha1
kind: EnvironmentClaim
metadata:
  name: env-<hash(owner UID, requestID, attempt)>
  ownerReferences: [{kind: Task, uid: ..., controller: false, blockOwnerDeletion: false}]
  finalizers: [environment.orka.ai/teardown]
spec:                                   # core only
  classRef: {name: ..., uid: ..., generation: 3, profileHash: sha256:...}
  poolRef: {name: ..., uid: ...}
  providerRef: {name: ..., uid: ...}
  owner: {kind: Task, name: ..., uid: ..., coordinationRootUID: ...}
  requestID: db
  purpose: "integration test"           # requester-written, at most 256 characters, redacted
  consumerGroup: team-a                 # resolved when the set first queues (section 6)
  queuedAt: ...                         # when the set first waited; orders queues
  desiredState: Pending                 # Pending -> Ready -> Released
  reservation: {ledgerGeneration: 42, admittedAt: ..., leaseUntil: ..., borrowed: false,
                charges: {count: 1, cpu: "2", memory: 4Gi, environmentHours: 1, microUSD: 40000}}
  pinnedEndpoints: [{host: k8s-1a2b.envs.example.internal, ips: [10.20.0.5], ports: [443]}]
  credentialGeneration: 1
  resetGeneration: 0                    # only for classes requiring reset (section 11)
  credentialNamespace: orka-env-creds   # from the pool (section 8)
  revision: {...}                       # only for classes requiring deploy-revision (section 11)
  sessionPeer: {...}                    # only for endpoints on the hosting cluster (section 9)
status:
  phase: Waiting                        # Waiting | Provisioning | Ready | Resetting | Releasing | Released | Failed
  waitReason: PoolCapacity              # PoolCapacity | GroupQuota | DailyLimit | ProviderNotReady | Held
  conditions: [Ready, ExpiryNotice, TeardownStalled]
  provider:                             # adapter only
    state: Ready                        # Provisioning | Ready | Deleting | Deleted | Failed
    endpoints: [...]
    connectionSecretRef: {name: ...}
    credentialGeneration: 1
```

The adapter provisions only a claim whose `spec.desiredState` is `Ready`, is idempotent by claim UID, enforces the class size, and reports `Deleted` for the exact claim UID when its resources are gone.

`attempt` counts how many times the Task's set has been given up and queued again (section 4, holds). It is kept in Task status, so a re-queued set never collides with an earlier attempt's claims that are still tearing down. A name already taken by a released claim moves the set to the next attempt.

### 2. How a Task asks: the requisition flow (D2)

A Task gets an environment only by naming a class. It never names a provider, an endpoint, a template or an image.

**Options.** Tools that call providers directly put provider code and credentials in the tool path and leave nothing to reconcile. Claims that the agent creates and then polls would change a live session's egress and credentials, and polling spends tokens. **Pre-declared claims admitted with the Task are chosen, with mid-task requests later through parked turns.** Credentials and egress are then in place when the session is admitted, nothing is held while waiting, and waiting spends no tokens. Fronting each environment with an MCP Tool server stays as a delivery mode (`Brokered`, section 8), not the interface.

**Pre-declared.** The Task lists what it needs:

```yaml
spec:
  environments:
    claims:
      - requestID: db
        classRef: {name: postgres-small}
        leaseSeconds: 1800              # optional, 300 to 7200; defaults to cover the Task (section 4)
        purpose: "run the migration tests"
    allowedClasses: [k8s-small]         # for later mid-task requests
    maxConcurrent: 2                    # default 1, at most 5
    maxLeaseSeconds: 3600
```

The field is immutable (CEL `self == oldSelf`) and frozen into the execution snapshot. Absent means no environments.

**No parking or schedules yet.** Parked continuations and scheduled runs copy the whole Task spec (`buildTaskContinuation`, and scheduled children in the Task controller), and each gets a new runtime. Until Session scope exists (open question 2):

- a Task with environments can't park: the broker refuses any wait that would park its turn, with a typed error, rather than let a continuation silently start over with fresh environments;
- CEL refuses `spec.environments` together with `spec.schedule`. Scheduled runs are created by the controller, so every run would claim environments on the strength of one `use` check made when the schedule was created;
- CEL refuses `spec.environments` together with `spec.sessionRef`. A Session's next Task restores the native agent state the supervisor captured from the previous one (`workers/acp/supervisor/native_session.go`, `internal/controller/acp_native_session.go`), and that state holds tool output, so it would carry a delivered value into a Task whose redaction set doesn't hold it.

**Mid-task, later.** A brokered `request_environment` tool will take a class from the frozen `allowedClasses`, a lease and a purpose, reserve through the same ledger as the Pending gate (section 3), and park the turn with a new `Environment` wait kind ([ADR 0041](0041-data-only-parked-turns.md)) until the claim is Ready. If the request doesn't fit, it answers `unavailable` with `retryAfterSeconds` at once, the 429 pattern, rather than parking for long. A claim behind a parked wait would be held by the wait and pass to the continuation. Parking, though, needs an appending `sessionRef`, and a continuation gets a new runtime, while section 8 delivers only to Task-scoped workspaces. So the mid-task slice waits for Session-scoped delivery (open question 2); the direction is decided, the slice isn't scheduled.

**Who may request what.** The `use` verb on `environmentclasses.environment.orka.ai` is checked for every class a Task names, including `allowedClasses`, along every path a Task is created:

- **Through Orka's API,** the API checks the person's `use` before it creates the Task, as it does for workspace classes (`authorizeKubernetesTaskCreate`).
- **Directly in Kubernetes,** class-use admission checks the request's own user. Worker identities hold no `use` on environment classes, so a direct create by a worker is refused.
- **Brokered delegation** creates children with the controller's identity, which holds `use`. The broker and the controller's preflight therefore check the child against its parent's frozen policy instead (section 10), never against the controller's permissions.
- **Monitors** carry their policy on the RepositoryMonitor, which stores no writer identity, so `use` is checked when the monitor is written, as for Tools. Through Orka's API, the API checks the person's `use` on every class in `RepositoryMonitor.spec.environments` on create and update, beside its check of Agent references (`authorizeAgentRefsUse`), because the API then writes the monitor with the controller's own client, which holds `use`. Class-use admission, newly registered for RepositoryMonitors, covers only direct Kubernetes writes. The policy is frozen per review (section 10).

The controller re-verifies identity and policy at preflight, not caller authority. The Agent may also bound environments with `ceiling.environments` (section 10).

**The admission this depends on is mandatory.** `--enable-environments` refuses to start unless Task provenance admission is on, whether in-process or external, and class-use admission covers environment classes. That matches what `validateWorkspaceProviderSecurityConfig` already requires for the workspace provider API. Without them, `use` would go unchecked, and the coordination links that subsets, conservation and consumer groups rely on would be unverified.

**Approval.** `EnvironmentClass.spec.approval` is `None` (default) or `Required`. A claim on a `Required` class needs a person's decision before admission. [#1663](https://github.com/orka-agents/orka/issues/1663)'s grants are the intended path, under its "cluster or cloud access, namespace-scoped, time-boxed" category, which is never auto-approved. Its first slice, though, issues grants only to controller-created continuations and keeps raw credentials from the agent. A pre-declared `SessionFile` claim fits neither. So until [#1663](https://github.com/orka-agents/orka/issues/1663) defines a grant for environments, a Task naming a `Required` class fails before admission with `EnvironmentApprovalUnsupported`. Nothing falls back to admitting it.

**Every refusal is typed** (section 4), and nothing falls back to a standing credential.

**Deferred:** IDE agents through the control-plane MCP server ([ADR 0043](0043-control-plane-mcp-server.md) replays REST as the human caller and has no Task to own a claim). **Non-goals:** environments shared across unrelated Tasks, environments that outlive their leases, agents choosing templates or images, and environments inside the agent's own sandbox, which is the execution workspace.

### 3. Admission: one ledger, one Pending gate (D4, D8)

**The ledger.** Task reconciles run in parallel, so a resourceVersion check on each claim can't stop two reconciles giving the same room to two claims. ADR 0079 rejects per-Task reservations for the same reason. Every environment reservation, release and settlement is therefore one compare-and-swap write to **one controller-only ledger Lease per installation**, in the controller namespace, named with a digest of the watched namespace as the slot ledgers are, under a new prefix that joins the Lease admission policy of ADR 0063's "Task admission ledgers are controller-only". The ledger holds:

- each open reservation: claim UID, pool UID, consumer group, coordination root UID, charges, and the borrowed flag;
- each pool's environment-hours over the rolling day (section 7);
- each group's decayed usage and its timestamp;
- one pending audit slot per claim, holding that claim's latest record until it is durable (section 12).

Rules:

- **One write per set.** A set that spans pools is reserved in one write, so the ledger never holds part of a set. Tree rules (section 10) are decided in the same write, from the coordination root UIDs the ledger holds. An old leader that hasn't stopped and a new one can't both spend the same room: the second write conflicts and reads again.
- **Claims mirror the ledger.** After the ledger write, the admitter writes `spec.reservation` onto each claim. The ledger is authoritative. On leadership, and after any conflict, the admitter rebuilds from an uncached read of the ledger and an uncached list of claims:
  - a ledger entry whose claim lacks its mirror gets the mirror written;
  - a ledger entry whose claim is gone is settled;
  - a mirror without a ledger entry on a claim no adapter has started (`desiredState: Pending`) is reverted;
  - a mirror without a ledger entry on a claim that may be live gets its entry back, even over capacity. It keeps running to its lease, and new sets wait until the pool is back under capacity. A live environment never drops out of the count.
- **Bounded.** The ledger fits in one object's annotations, as the slot ledgers do, so everything in it has a fixed maximum: open reservations, pools, consumer groups and pending audit slots. The sum of every pool's `maxConcurrent` must fit in half the reservation maximum, which leaves the other half for live claims re-added over capacity during a rebuild. The audit slot maximum equals the reservation maximum. Pools are counted in creation order, and a pool that would take the sum past the bound is `Ready=False`, as is any pool or group past its own maximum. A claim takes its audit slot in the same write that reserves it and keeps it, even after its reservation settles, until its last record lands. Admission needs a free slot as well as room, so it stops while every slot is held, and a claim already admitted always has its slot.
- **Fixed-size entries.** Kubernetes limits an object's annotations to 256 KiB in total, so every entry has a fixed encoded size, and no entry holds free text or an identity: a reservation at most 192 bytes (UIDs, a group index, charges, timestamps, flags), an audit slot at most 256 bytes (section 12), a pool's hourly buckets 24 × 16 bytes, and a group's usage 64 bytes. The maxima are 256 open reservations, 256 audit slots, 64 pools and 64 consumer groups, which come to about 140 KiB (48 KiB of reservations, 64 KiB of slots, 24 KiB of pool buckets and 4 KiB of group usage), leaving more than 40% of the limit as margin. So the pools' `maxConcurrent` sum is at most 128 per installation in this version; more needs a sharded ledger.
- **Fail closed.** A read error, an unsynced cache or a write conflict that doesn't resolve admits nothing.
- **Rounding.** Charges round up, and refunds round down.

**The Pending gate.** Environment admission runs in `TaskReconciler.handlePending` on the leader, beside the namespace and child slots and ADR 0079's token budgets, in one order:

1. **Preflight.** Checks that need no capacity, so a Task that can never run holds nothing:
   - the feature is enabled, and the storage provider reports the audit family (section 12);
   - the Task's type, runtime and pool shape can take delivery (section 8);
   - every class is Ready, carries the profile hash frozen at admission, and isn't `Required`;
   - every class is allowed by the Agent ceiling, the parent's policy and the monitor policy, where they apply.
2. **Holds.** While a hold from [#1671](https://github.com/orka-agents/orka/issues/1671) is active, nothing is admitted (section 4). This step does nothing until [#1671](https://github.com/orka-agents/orka/issues/1671) lands.
3. **Room checks, reserving nothing.** ADR 0079's token room check, then the environment fit check. Every pool the set touches must have room under its capacity, the claim's consumer-group quota and the rolling daily limit. The set must be at the head of its queue in each of those pools. A Task that doesn't fit waits under `WaitingForEnvironment` with the reason, holding no slot and no reservation. The claims exist from here on with `desiredState: Pending`, and `spec.queuedAt` records when the set first waited.
4. **Slots.** The namespace and child slots, as today.
5. **Reservations.** The ledger reserves the set; then ADR 0079 reserves tokens; then the audit record of each admission is written (section 12); and only then are the claims set to `desiredState: Ready`. If any step is refused or fails, which a reservation can only do if room changed since step 3, everything taken in steps 4 and 5 is released and the Task waits again at its original queue time. No adapter has started on the claims at that point.
6. **Ready.** The Task stays `Pending` under `WaitingForEnvironment` (reason `Provisioning`) until every claim is Ready, holding its slots and reservations, as an agent Task holds its slot while a RuntimePool cold-starts. The agent Task is bound and queued only then.
7. **Capability.** A runtime advertises its capabilities only once it runs. Before the first prompt, the dispatcher checks that the session's runtime advertises `supportsEnvironmentCredentials`. If it doesn't, the Task fails with `EnvironmentDeliveryUnsupported` before any prompt, and its claims are released. Built-in runtime images are pinned with the controller, so in practice this fails only for a misconfigured image, but the check is the capability, never the image's name.

Checking before taking anything keeps a Task that is waiting for capacity from holding slots or token room.

**Queues.** Each pool keeps a queue per consumer group, ordered as section 6 says. As in ADR 0079, only a wait for room in a pool holds that pool's queue. A Task waiting for a slot, for token room or for another pool holds nothing here, and nothing holds room for it. A Task refused only by tokens therefore waits in the token queue alone, so the two gates can't each hold a head the other blocks.

**Hold-and-wait (D8).**

- A pre-declared set is admitted whole, before anything is held. A set that spans pools holds nothing until all of its pools fit at once.
- Once a multi-pool set has waited past the aging threshold (`--environment-queue-aging`, default 10 minutes), it holds its own group's queue in every pool it touches, and other groups' borrowing there, until it fits. It never delays another group's admission within that group's nominal quota (section 6). Aged sets are ordered among themselves by one installation-wide order, oldest `queuedAt` first, so two aged sets can't each hold one pool the other needs. That bounds an aged set's wait, at the cost of idle capacity in those pools meanwhile.
- A Task whose coordination tree already holds claims never queues for more. A delegated child whose set doesn't fit at once fails with `EnvironmentUnavailable` (reason `TreeHoldsEnvironments`). So no tree waits for environments while holding some, and the parent decides whether to retry.
- A monitor keeps at most one Task waiting for environments, enforced where it creates Tasks (section 10), as ADR 0079 does for budgets.

### 4. Overrun defaults (D5)

When a request or a running environment hits a limit, the action is always explicit, typed, preceded by notice where there is something to lose, and never a silent kill.

**Options considered for a set that doesn't fit:**

| Option | For | Against |
| --- | --- | --- |
| Reject at once (the hosted-sandbox 429) | Simplest; no queue to manage | A pre-declared Task fails on any brief contention; a burst from a monitor thrashes |
| Wait without a bound (Kueue) | No spurious failures | Agent Task deadlines run from creation, so an unbounded wait turns into timeouts that read as failures; waiting work piles up |
| **Wait with a bound, then fail with a typed reason (chosen)** | Absorbs ordinary contention; a lasting shortage surfaces as a reason consumers can tell apart from a failed change | One more timeout to tune |

**Options considered for a lease that runs out while its Task runs:**

| Option | For | Against |
| --- | --- | --- |
| Extend automatically while the Task runs | Never interrupts work | Spend with no bound; a stuck Task keeps paying |
| Release and let the Task continue | Keeps work that no longer needs the environment | The session's egress to the released address is part of its immutable workload and can't be withdrawn, and that address may be handed to something else |
| Continue in a fresh workload without the egress | Keeps the Task and drops the access | Needs a data-only move of a running session to a new workload; not built (open question 1) |
| **Lease covers the Task by default; if it runs out first, notice, then release and end the session with a typed reason (chosen)** | Bounded spend; no egress outlives its claim; rarely triggered, because release at Task end settles only the time used | A Task that needed longer than its class allows ends early |

**Defaults:**

| Case | Action | Default and why |
| --- | --- | --- |
| Set doesn't fit | Wait under `WaitingForEnvironment`; at the bound, fail with `EnvironmentUnavailable` and release everything | `min(--environment-wait-timeout, time left before the Task's deadline)`, default 10 minutes. With the 10-minute provisioning default, a Task that waits for both still has a third of the 30-minute default agent Task timeout to work; Tasks that claim environments should set longer timeouts. Held time ([#1671](https://github.com/orka-agents/orka/issues/1671)) doesn't count. |
| Provisioning doesn't finish | The claim fails; the Task fails with `EnvironmentFailed` and its other claims are released | `min(class provisionTimeout, time left before the Task's deadline)`; `provisionTimeout` defaults to 10 minutes, at most 1 hour |
| Lease length | — | `min(leaseSeconds if set, class lease.max, Task maxLeaseSeconds, time left before the Task's deadline)`. Without `leaseSeconds`, the lease covers the Task's remaining deadline up to `lease.max` (default 2 hours). Release at Task end settles only the time held, so a lease that covers the Task costs nothing extra. |
| Lease nears its end before the Task does | `ExpiryNotice` on the claim, and written to the session's notice file (section 8) | `min(5 minutes, 10% of the lease)` before `leaseUntil` |
| Lease ends before the Task does | The claim is released and the Task's session ends: the running prompt is cancelled through the existing cancel path, never replayed, and the dedicated workload is retired. The Task ends with `EnvironmentReleased` (detail `LeaseEnded`). | — |
| Absolute bound | Released at `admittedAt + maxLifetime`, the same way | Class `lease.maxLifetime`, default 8 hours |
| Task ends | Its claims are released at once | — |
| A lender within its quota waits while borrowed claims run | Borrowed claims get `ExpiryNotice`, then are released after `reclaimGracePeriod`, newest first, until the lender fits. A reclaimed claim's Task ends with `EnvironmentReleased` (detail `Reclaimed`). Borrowed claims aren't extended while a lender waits. | `reclaimGracePeriod` 5 minutes. The lender's wait bound pauses while a reclaim it triggered is in progress, because the capacity returns only when the reclaimed claims are `Deleted`; the lender's Task deadline still applies. A group that can't accept reclaim sets `borrowingLimit` to zero. |
| An operator lowers a group's quota or a pool's capacity | Running leases continue; no extensions; new sets wait | — |
| Usage above the class size | The provider enforces the size; conformance proves it | Core measures nothing here |
| Spend | Reserved for the whole lease at admission, so a lease can't overrun its reservation; time spent tearing down after release isn't charged to the Task (section 7) | — |
| An active hold | No claim is admitted, extended or reset, and mid-task requests are refused with `work_held`. A Task still `Pending` gives up its claims, which are released, and once the hold lifts it queues again at its original queue time, with its next `attempt` (section 1), as [#1671](https://github.com/orka-agents/orka/issues/1671) has held queued Tasks give up pool reservations. Release, expiry, teardown and abandon continue, because they stop more. Credential rotation continues too: it grants nothing new, and stopping it would let credentials expire inside running Tasks, where the failures would look like failures of the change. Running leases aren't paused. When the hold cancels a Task, its claims are released like any ended Task's. | Applies to installation holds and to per-Agent or per-monitor scopes for the Tasks they cover |

**Releasing a claim while its Task runs always ends the session.** That covers lease end, `maxLifetime`, reclaim, a provider or pool set to `Disabled`, an isolation violation, a failed re-delivery and an operator deleting the claim. The prompt is cancelled through the existing cancel path, the dedicated workload is retired, and the Task ends with `EnvironmentReleased` or `EnvironmentFailed` and the cause. The session's egress to the claim's addresses is part of its immutable workload, so ending the session is the only way to withdraw it.

**Typed reasons.** `EnvironmentUnavailable` (capacity, quota, daily limit, provider not Ready, wait bound, a tree that already holds claims), `EnvironmentFailed` (provisioning failed or timed out, an isolation check failed, re-delivery failed) and `EnvironmentReleased` (lease ended, reclaimed, provider disabled, deleted) are distinct Task reasons. None is a failure of the change. A consumer such as a repository monitor treats them as environment outcomes, as [#1513](https://github.com/orka-agents/orka/issues/1513) did for validation, never as merit failures and never as a pass.

**No other preemption.** A running claim is stopped only by the causes above. `Draining` stops new claims and leaves running ones alone. Priority never preempts (section 6).

### 5. Reclamation (D6)

**Options considered:**

| Option | For | Against |
| --- | --- | --- |
| Tear down in the Task finalizer | One owner | A provider outage wedges Task deletion, the defect in [#1585](https://github.com/orka-agents/orka/issues/1585) |
| Delete without a finalizer and let the provider clean up | Never blocks anything | Paid resources and live credentials leak silently, and capacity accounting drifts |
| **A claim finalizer run by its own controller with per-claim backoff, a stalled condition and an explicit abandon (chosen)** | Task deletion never waits; leaks stay visible and bounded by capacity | A dead provider holds capacity until someone acts |

**Chosen contract:**

1. **Its own controller.** An `EnvironmentClaimReconciler` with its own worker count (`--environment-claim-workers`) runs teardown. The Task reconciler only releases claims (sets `desiredState: Released`) when its Task ends, and does nothing for environments when a Task is deleted. Owner-reference garbage collection deletes the claims. The claim reconciler releases any claim being deleted, then runs the teardown.
2. **Never admitted.** A claim whose spec never reached `Ready` drops its finalizer and its ledger entry at once. No adapter has touched it.
3. **Proof of deletion.** Otherwise the finalizer comes off only when the adapter reports `Deleted` for this exact claim UID. Then the ledger entry is settled.
4. **Backoff.** Identical failures back off per claim, from 10 seconds doubling to 15 minutes. The backoff resets when the claim generation, the adapter's status or the provider heartbeat changes. There are no fixed short requeues. A claim whose provider heartbeat is stale backs off at the cap.
5. **Stalled.** After `--environment-teardown-deadline` (default 1 hour) the claim gets `TeardownStalled` with an Event and keeps retrying at the cap. Its pool capacity stays held until `Deleted` or abandon. That is deliberate: the resource probably still exists and still costs, and a provider that keeps failing to tear down runs its own pool out of capacity, where it shows, instead of leaking without limit.
6. **Abandon.** A person's assertion that the resource was deleted out of band, or that the leak is accepted.
   - The person sets two annotations: `environment.orka.ai/abandon: <claim UID>` and `environment.orka.ai/abandoned-by` with their own username and UID. The claim's admission policy requires the custom `abandon` verb on `environmentclaims`, and that `abandoned-by` equals the request's own user, as [#1671](https://github.com/orka-agents/orka/issues/1671) proposes for the person who releases a hold. The controller, adapters, workers and the API editor role never hold the verb.
   - A claim qualifies if its `desiredState` is `Released`, or if it is being deleted (`deletionTimestamp` set), which is how a claim ends when its Task or namespace is deleted, and covers claims that were never admitted. While the controller runs, it acts on an abandon only after it has released the claim and ended any session that could reach it. Revoking the credential is the adapter's job; if the adapter is dead, the credential lives until it expires, which is why per-claim TTLs stay short. An annotation with another claim's UID is ignored, so a copied manifest can't abandon a new claim of the same name.
   - The controller then removes the finalizer and settles the ledger entry. The claim is counted in `pool.status.abandoned` and `orka_environment_abandoned_total`, emits `EnvironmentAbandoned`, and its audit record (section 12) keeps who abandoned it and when.
   - The admission policy can't see whether a deleting claim's session still runs. So whenever the controller finds a running Task whose claim is gone, it ends that Task's session as section 4 does, with `EnvironmentReleased` (detail `Abandoned`), and the adapter's orphan sweep removes what is left.
   - **Without the controller,** after a rollback, an uninstall or a crash-looping controller, the same person may remove the finalizer themselves from a claim that qualifies, with both annotations matching and the verb. The admission policy allows exactly that and nothing else. A deleted claim may still have a running session, for example when an operator deleted the claim itself, so an adapter treats a claim being deleted as released: it revokes the credential and tears down, and its orphan sweep removes what is left (below). The controller settles the ledger entries of claims that are gone the next time it runs.

   Rejected for abandon: no abandon at all (a dead adapter would wedge namespace deletion for ever); abandon after a deadline by itself (a paid resource and a live credential would leak without anyone deciding); and removing the finalizer without the verb (no record, and capacity accounting goes wrong).
7. **Providers sweep their own orphans.** An adapter keeps the claim UID on everything it creates, and deletes resources whose claim no longer exists within the class's `maxLifetime`. Conformance checks it. This is what still cleans up after an abandon, or after a controller that is gone.
8. **Providers enforce the lease themselves.** An adapter tears down at `leaseUntil` plus a grace period, at `maxLifetime`, and as soon as the claim is being deleted, even if core never releases the claim. A stopped or rolled-back controller therefore can't keep a paid environment alive past its lease.
9. **Provider deletion** is blocked by each installation's finalizer while that installation's pools, classes or claims reference the provider. `Disabled` permits only release, teardown and abandon (ADR 0015).

### 6. Contention and fairness (D7)

**Options:**

- Reject at the cap: pre-declared Tasks fail instead of waiting, and bursty monitors thrash.
- FIFO with per-group caps: no guarantee, and idle capacity is wasted.
- Delegate to Kueue: it admits Pods on this cluster, while target-cluster, VM and hosted environments aren't Pods. It preempts by deletion. [#1685](https://github.com/orka-agents/orka/issues/1685) gives the reasons Orka doesn't build on it.
- **Kueue's Admission Fair Sharing shape without preemption (chosen).**

The rules:

- **Guaranteed quota per consumer group.** A pool's `consumerGroups` give each group a `nominal` quota (count, cpu, memory, gpu) and a `borrowingLimit`. The nominal quotas must sum to no more than the pool's capacity, or the pool is `Ready=False`. A group always fits within its nominal quota, and borrows idle capacity beyond it up to its borrowing limit. A pool without groups behaves as one group.
- **Membership comes only from attributes Orka vouches for**, never from Task labels, the repository URL or `agentRef`, which the creator controls:
  - the Task's automation owner, the RepositoryMonitor or RepositoryScan that created it. A controller owner reference isn't enough: provenance admission freezes it after create but doesn't stop a direct create from setting one, and Tasks created before this record carry whatever their creator wrote. So the controller records the owner in a new annotation, `environment.orka.ai/automation-owner`, when it creates a monitor or scan Task, and slice 3 has provenance admission reserve that annotation to the controller, in the in-process webhook and in the contract an external one must meet. The controller can't see what an external webhook enforces, so with `--task-provenance-admission-external` the annotation counts only when `--task-provenance-external-reserves-automation-owner` (default off) asserts that the webhook reserves it. Only Tasks carrying a trusted annotation count, so a Task created before the check, or by anyone else, never joins a group through its owner;
  - the requester's verified groups or subject in `spec.requestedBy`, always qualified by its issuer, and only when the Task's sealed requester stamp verifies (`RequesterStampValid`, `internal/connectors/provenance.go`). The stamp's HMAC covers the Task UID, issuer and subject, not the groups. The groups are protected because only Orka's API sets them when it stamps, and provenance admission refuses any change to the requester of a stamped Task. A requester identity a worker wrote, without the stamp, doesn't count;
  - a delegated child or a continuation always takes its coordination root's group, found through the links provenance admission verifies, so a child can't move itself into another group.

  ```yaml
  consumerGroups:
    - name: team-a
      members:
        repositoryMonitors: [team-a-repos]          # automation owners, by name in this namespace
        repositoryScans: [team-a-scan]
        requesterGroups:                            # verified groups from a stamped requester
          - {issuer: https://login.example.com, group: team-a}
      nominal: {count: 4, cpu: "16", memory: 32Gi}
      borrowingLimit: {count: 4}
  ```

  A Task matching no group falls into the pool's default group, which has a nominal quota of its own (zero unless set). A Task matching more than one group takes the first in the pool's list.
- **Order within a group.** The order of [#1685](https://github.com/orka-agents/orka/issues/1685) once its dispatch slice ([#1687](https://github.com/orka-agents/orka/issues/1687)) lands: priority class set by a person with standing, then requester rounds, then the bounded in-class score, then arrival, through the same function the dispatcher uses. Until then, the existing queue order (`rankTaskForQueue` and `taskQueueRankLess`), as ADR 0079 uses it, with `spec.queuedAt` as the queue time. `Task.spec.priority`, which any creator can set, orders work only within its own group and never takes another group's quota.
- **Order between groups for borrowed capacity.** When sets from several groups want the same idle capacity: priority class first (only a class [#1685](https://github.com/orka-agents/orka/issues/1685)'s authority rules set, never `spec.priority`), then the group with the lower decayed usage, then age. Aging works inside a class, as [#1685](https://github.com/orka-agents/orka/issues/1685) requires, and never lifts a set into a higher class. Nominal quota is never affected by class: a `High` set in one group never takes another group's guaranteed share.
- **Decayed usage** is environment-hours per group with a half-life (default 1 hour), kept in the ledger with its timestamp, so a leader change doesn't reset it.
- **No backfill.** If a group's head doesn't fit, smaller sets behind it wait too, so a stream of small sets can't starve a large one. Aging bounds the wait of a set that spans pools (section 3).
- **Preemption.** None by priority. Borrowed claims are reclaimed with notice when a lender within its nominal quota waits (section 4), so the guarantee holds. One case is a known gap: a reclaimed claim whose teardown stalls still holds pool capacity, counted against the borrowing group, so the lender stays short until teardown or abandon, and `TeardownStalled` shows why. Anything stronger waits for the preemption record [#1685](https://github.com/orka-agents/orka/issues/1685) calls for.

### 7. Spend (D3)

**Two layers.** Capacity and fairness live on pools (this record). Money lives in one generic micro-USD budget shared with model tokens.

**Options:**

| Option | For | Against |
| --- | --- | --- |
| A sibling `EnvironmentBudget` in micro-USD | Ships on its own | Two budget kinds and two ledgers to split one envelope across |
| One budget kind that mixes capacity limits and money | One object | Capacity limits and spend behave differently on overrun, and capacity already lives on pools |
| A meter field in ADR 0079's phase 1 | Early | Phase 1 deliberately has no money unit until [#159](https://github.com/orka-agents/orka/issues/159)'s catalog settles; forcing one now fixes it early |
| **The environment meter here, priced into the money limits of ADR 0079's phase 2 (chosen)** | One envelope, one ledger shape, one Pending gate; Kueue-style capacity beside a money budget | Until phase 2 lands there is no money bound |

**The environment meter.**

- Every class carries `cost.microUSDPerHour` (required, zero allowed). It is the operator's price, not the provider's bill.
- At admission a claim reserves `rate × lease`, rounded up.
- At release it settles at `rate × (release time − admittedAt)`, rounded up to the minute. Teardown time after release isn't charged to the Task, because it is the provider's delay, not the Task's use. It still costs, so the pool records it as teardown overrun, with metrics, and counts it in the pool's rolling daily hours when the claim is `Deleted` or abandoned.
- Reservations and charges are recorded in the ledger, on the claim, and in its audit record.

**The bound.** ADR 0079's phase 2 needs two changes for this, and this record asks for both:

- its money limits count environment charges from this meter beside priced token charges, reserved at step 5 of the Pending gate;
- its selection covers any Task that holds environments, whatever its type, since 0079 selects only `type: agent` and `type: ai` Tasks.

If phase 2 is accepted without them, environment money limits ship as a sibling `EnvironmentBudget` in the same micro-USD unit, with the same ledger shape and windows, so the two can merge later. That fallback is decided here, not left to a later record.

**Until then there is no money bound,** and the documentation says so. What bounds spend is:

- each pool's maximum spend rate, the sum of its capacity times its classes' cost, shown in pool status;
- `dailyLimit.environmentHours`, which a pool must set when any of its classes has a non-zero cost; a priced pool without one is `Ready=False`. It is a rolling 24-hour window, kept in the ledger in hourly buckets, as ADR 0079 keeps its windows. A claim reserves its whole lease in hours at admission, so the limit bounds leased time rather than reporting it, and settlement refunds the hours not used. Teardown overrun is added when it ends, so a pool whose teardowns run long admits less;
- the mandatory lease and `maxLifetime`;
- release at Task end.

### 8. Credential delivery and egress (D9)

**Where credentials live.** The adapter writes each claim's connection Secret in its pool's **credential namespace** (`EnvironmentPool.spec.credentialNamespace`), never in the watched namespace.

- The namespace must be one that the pool's provider lists in `credentialNamespaces`, bound there to this installation's watched namespace. The cluster admin owns that list. The adapter refuses a claim whose credential namespace isn't bound to the claim's own namespace, and core refuses a pool whose credential namespace another provider also lists. So two installations can't share a credential namespace, one installation can't aim its pools at another's, and one adapter can't read another provider's claim credentials.
- Core also checks that it differs from the watched namespace, the controller's namespace, `--acp-runtime-namespace`, the agent-host namespace and every namespace under a provider's `hostNamespacePrefix`. Only the controller and that provider's adapter, through Roles the operator binds, can touch Secrets there. Worker, runtime, publisher and agent identities have nothing there.
- The claim spec names the namespace, so a cluster-scoped adapter serving several installations knows where to write. Core reads it uncached, or through a cache scoped to the credential namespaces its pools name.
- Before delivering, core checks that the Secret is labelled with the claim UID and named in the claim's `status.provider`.
- Core never holds a provider's own credentials. It relays per-claim connection credentials. The adapter rotates them when core raises `spec.credentialGeneration`.

**Why not the watched namespace.** Worker identities there can get Secrets, list Pods, read Pod logs, port-forward into Pods and create and delete NetworkPolicies (`config/rbac/worker_role.yaml`). A credential in a Secret there, in a Pod's output, or behind a Pod's port is within reach of other Tasks' agents.

**Delivery modes:**

| Mode | Agent sessions (ACP) | Container and native Tasks | Credential in the sandbox |
| --- | --- | --- | --- |
| `SessionFile` (default; TTL from the class, default 15 minutes, environment-scoped) | A new fenced harness v2 operation writes the files into the session's private tree, at session admission and on each rotation. The runtime must advertise `supportsEnvironmentCredentials` in `/v2/capabilities`. | Refused with `EnvironmentDeliveryUnsupported`. A later slice delivers to container Tasks only when their Jobs run in a namespace where no worker identity is bound (below). | Yes: scoped, short-lived, per claim |
| `Brokered` (later) | An MCP Tool fronts the environment | n/a | No |
| `EgressInjected` (later) | Injected by a workspace provider that advertises the `runtime.egress-credential-injection` feature, within [ADR 0045](0045-substrate-egress-credential-injection.md)'s limits | n/a | No |

**Agent sessions: where.** Only a dedicated single-session `acp-ws-*` pool with a Task-scoped workspace takes environments.

- A shared pool or an external `runtimeRef` runtime fails at preflight with `EnvironmentRequiresDedicatedRuntime`.
- So does a Session-reused workspace: a continuation's claims can't be compiled into a workload that already exists.
- The pool's workload must carry its network permissions as a NetworkPolicy (`WorkloadRequest.runtime.networkPolicy`). A provider whose workloads use the host-name egress allowlist can't be pinned to checked addresses, because its gateway resolves names itself. Its Tasks fail at preflight with `EnvironmentRequiresPinnedEgress`. They can take environments once the shared workspace contract gains a capability-admitted pinned-address egress rule and the provider advertises it, a change to [orka-workspace](https://github.com/orka-agents/orka-workspace) listed in the slices.
- Pinned egress opens a whole address and port, so what else answers there matters. A class declares `endpointAddressing`:
  - `Dedicated`: every endpoint address and port serves only this claim's environment, and refuses any caller without this claim's credential;
  - `Authenticated`: the address is shared, such as a target cluster's API server that serves every claim's namespace, but it serves only the provider's own service, accepts only this claim's credential for this claim's resources, and gives a caller with no credential, or with another claim's, nothing of any claim;
  - `Shared`: the address also fronts other services or tenants, such as a shared load balancer or an anycast edge that routes by host name.

  ACP delivery takes `Dedicated` and `Authenticated`, each proved by conformance (section 9). A `Shared` class fails at preflight with `EnvironmentDeliveryUnsupported`, because it would open the session to everything behind the address. It waits for `Brokered` or `EgressInjected`.

**Agent sessions: what core compiles at session admission.** All of it goes into the workload request the provider applies, which is then frozen:

- egress rules for exactly the claims' pinned addresses and ports, as `ipBlock` /32 or /128 entries;
- for a claim whose endpoints run on the hosting cluster (`HostSandboxed` or `HostShared`), egress rules that select the claim's own host namespace (section 9) instead, never a Pod label, because Pod addresses change when Pods are replaced, an `ipBlock` on a Service address is unreliable once the address has been translated, and a label may be something the agent can write.

The egress rules are the security property, not DNS: a host that later resolves outside the pinned set fails to connect and reaches nothing new. So that connections don't depend on DNS either, the adapter's connection files address each endpoint by its pinned addresses and use the host name only to verify TLS where the client allows it (a kubeconfig's `server` and `tls-server-name`, for example). Conformance checks it per class.

**Releasing a claim ends the session.** Egress granted to a running workload can't be withdrawn from it. So a claim released while its Task runs ends that Task's session, as section 4 says, and a rotation that changes the pinned addresses is treated as a failed re-delivery.

**Agent sessions: the files.**

- The files go into the session's private, ephemeral tree, mode 0600 and owned by the session UID, never into the durable workspace directory. So core never puts them in workspace data, a checkpoint or a snapshot (an agent that copies one there is caught only by the publication check below), the same rule [ADR 0025](0025-substrate-backed-runtime-pools.md) and [ADR 0027](0027-substrate-data-only-suspension.md) keep for the supervisor's own credentials.
- The capability is admitted by the runtime's advertisement, never its name, and is checked before the first prompt (section 3, step 7). The harness client rejects response fields it doesn't know (`internal/harness/v2/client.go`), so the controller ships before runtime images that advertise it. The operation joins the runtime interface that ADR 0080 ([#1534](https://github.com/orka-agents/orka/pull/1534)) proposes to publish.
- The credential travels the same controller-to-supervisor channel that already carries the pool's bootstrap credentials and every authorization header (ADR 0025). This record adds no weaker path. Requiring TLS on that channel would cover both, and is left to the runtime interface (open question 6).
- Delivered values join the session's exact-match redaction set, enforced by the supervisor's credential redactor over transcripts, tool output and logs.
- **Refused, not redacted, on the way out.** The redactor scrubs outgoing events only, and `SessionFile` is the first credential the agent process itself can read. An agent following injected instructions could otherwise copy it into the watched namespace through a brokered tool, for example a `delegate_task` prompt that becomes a child Task's spec. So any agent-originated write that contains a delivered value is refused:
  - the supervisor's MCP proxy refuses a brokered tool call whose arguments contain one;
  - the controller's broker refuses it again for every persistent write it makes for the agent: created or delegated Tasks, Agents, memory proposals, connector and forge writes, and result submission;
  - the workspace delta is checked before anything uses it. The supervisor's pre-upload check (`workspaceDeltaContainsSessionCredential`), which today covers the provider-proxy and MCP-proxy credentials and poisons the session before any upload, also covers delivered values. The controller checks the delta again when it receives it, before it creates a validation Task or capability Secret from it ([ADR 0038](0038-repository-monitor-repair-validation.md)) or a Publication. So neither the watched namespace nor publisher identities ever receive the values;
  - native Session capture is off for a session with environments, and such a Task can't name a Session (section 2).

  The controller reads the values uncached from the credential namespace and keeps them only in memory. The checks match exact values, as the redactor does, so a value the agent transforms, by encoding or splitting it, can still get out. Its reach is bounded by the TTL, the claim's isolation and revocation at release, and `Brokered` and `EgressInjected` remove it (open question 8). Core's tests cover each refusal.
- The agent learns of its environments from a short generated system-prompt section: request ID, class description, kind, endpoint hosts, file paths and lease expiry. The system prompt is written once, so later news, such as an `ExpiryNotice` or a rotation, goes into a notice file in the same private tree, written by the same fenced operation and named in that section. Neither shows a credential.

**Container Tasks, later.** Their Jobs run in the watched namespace today, where other agents can read Pod logs, port-forward and add NetworkPolicies, and Job logs have no exact-value redactor. A later slice may deliver to container Tasks only when all of this holds:

- the Job runs in a namespace where no worker identity is bound;
- the union of every NetworkPolicy selecting its Pod is checked before release and while it runs;
- endpoints are reached by their pinned addresses, with no DNS egress;
- its output is redacted before anyone can read it.

Native `type: ai` Tasks aren't planned: their `code_exec` Jobs couldn't see the files.

**The environment's own egress.** The agent can drive code inside the environment, so anything the environment can reach, the agent can reach through it. A class's own `egress` list is therefore empty by default. A non-empty one is allowed only where an `EnvironmentIsolationPolicy` selecting the namespace sets `allowEnvironmentEgress: true` (section 9). That makes the widening a cluster admin's recorded decision, instead of a comparison with the session's NetworkPolicy, which has no host names to compare against.

**What stays out.** Git read and publication credentials never take part. Task status carries only `{requestID, class, phase, expiresAt}` per claim. Events, logs, metric labels and transcripts carry no credential, Secret name or provider-native identifier.

**Rotation.** Before `credentialTTL` runs out, core raises `spec.credentialGeneration`, the adapter rotates, and core re-delivers with a new fence. A failed re-delivery releases the claim, which ends the session. Rotation continues under a hold (section 4).

### 9. Isolation (D10)

**A class declares three axes,** and each applies to **every component the agent can send input to**: workloads, virtual control-plane pods and syncers, databases, proxies, and any code the claim deploys.

| Axis | Value | Meaning |
| --- | --- | --- |
| `controlPlane` | `None` | No Kubernetes API for the agent (a database, an HTTP service, a VM, a hosted sandbox) |
| | `Virtual` | A virtual API server, such as vcluster |
| | `TargetNamespace` | Namespace-scoped RBAC on a registered cluster other than the hosting one |
| | `TargetCluster` | A whole dedicated cluster |
| | `HostNamespace` | Namespace-scoped RBAC on the hosting cluster |
| `dataPlane` | `SeparateInfrastructure` | Every agent-reachable component runs off the hosting cluster's nodes |
| | `HostSandboxed` | On hosting nodes, every agent-reachable component runs under an allowlisted sandboxed runtime handler |
| | `HostShared` | On hosting nodes, sharing their kernel |
| `tenancy` | `Dedicated` | Own nodes, VM or cluster per claim |
| | `Sandboxed` | Shared nodes, with each claim's workloads under a sandboxed runtime |
| | `SharedKernel` | Shared nodes and kernel with other claims or tenants |

`runtimeClassName` is required when `dataPlane` is `HostSandboxed` or `tenancy` is `Sandboxed`.

**Default, with no `EnvironmentIsolationPolicy` selecting the namespace:**

- `controlPlane`: anything except `HostNamespace`;
- `dataPlane`: `SeparateInfrastructure` or `HostSandboxed`;
- `tenancy`: `Dedicated` or `Sandboxed`;
- no environment egress of its own (section 8).

That is the line the products built for untrusted code draw, a kernel boundary and no host API, applied both between the agent and the host and between claims. `SharedKernel` is outside the default because core can't verify who else shares a kernel. A provider is cluster-scoped and may serve several installations, and a target cluster may host other tenants. A claim that runs a pull request's code can reach another claim's workloads through a shared kernel, which matters most when the other claim holds evidence.

**Widening and narrowing.**

- An `EnvironmentIsolationPolicy` is cluster-scoped and admin only. It selects namespaces, lists allowed values per axis, and may set `allowEnvironmentEgress`. When several select a namespace, their intersection applies, and environment egress is allowed only if every one allows it. An axis a policy leaves out keeps the default, never "any".
- `HostNamespace` and `HostShared` need two locks: a policy that allows them, and the controller flag `--environment-allow-host-exposure` (default off).
- A class outside its effective policy is `Ready=False`.
- The first real provider, a namespace with per-claim ResourceQuota and LimitRange on a registered target cluster, is `TargetNamespace` / `SeparateInfrastructure` / `SharedKernel`. It needs a policy that allows `SharedKernel` for the namespaces it serves, or a sandboxed RuntimeClass on the target to reach `Sandboxed`. Its endpoint is the target cluster's API server, which serves every claim's namespace, so its addressing is `Authenticated` (section 8), and its conformance has to prove that.

**Trust anchor, and what core verifies itself.** The operator who registers a provider and its classes is the trust anchor. Provider features and conformance reports are self-reported, and registering a target cluster is the operator's assertion that it holds nothing else sensitive. Core checks what it can.

- **Endpoint addresses: allowed in, then denied out.** When the adapter reports endpoints, and on each rotation, core checks each one. Its host must match the class `endpointHostPattern`, and every address the adapter reports for it, and every address its host resolves to, must:
  - fall inside the provider's `endpointCIDRs`, a positive allowlist the operator sets at registration;
  - not fall in a fixed set core always denies, whatever the flags say: loopback, unspecified, link-local (which holds the cloud metadata address 169.254.169.254), the IPv6 metadata address `fd00:ec2::254`, and multicast;
  - not fall in the hosting cluster's node, pod or service CIDRs, its API server addresses, or the controller Service, from `--environment-forbidden-cidrs`. If the flag is unset, every claim fails.

  The reported addresses are pinned into `spec.pinnedEndpoints`, and compiled egress uses only those.
- **Endpoints on the hosting cluster.** `HostSandboxed` and `HostShared` endpoints run on hosting nodes, so their addresses fall inside the pod or service CIDRs. They are allowed only when each pinned address belongs to a Pod or Service in the claim's own host namespace: one the adapter creates for that claim alone, named under the provider's `hostNamespacePrefix` and recorded in `status.provider`. Core matches the addresses against those objects itself, and egress selects that namespace rather than the addresses (section 8). Ingress into that namespace is denied except from the claim's own Pods and from the claim's session workload, which core names in `spec.sessionPeer` (the namespace and Pod selector of the Task's dedicated session workload, known from its pool) when it sets the claim Ready (section 3, step 5); the adapter applies that rule before reporting Ready, and conformance proves that a Pod in the watched namespace can't connect. Core never relies on a claim-UID label for this, because under `HostNamespace`, or with a syncer that passes labels through, an agent may be able to create a Pod carrying another claim's label.
- **API server identity.** For every class whose `controlPlane` isn't `None`, the endpoint's serving certificate chain must not match the hosting API server's CA or serving certificate.
- **Waivers for host exposure.** `HostNamespace` endpoints are the hosting API server, so they waive the API server identity check and the API server address in the denied set, and nothing else. `HostShared` waives the runtime-handler check below. Each waiver is recorded in class status, and both need the two locks above.
- **Pods on the hosting cluster.** For `HostSandboxed`, and `Sandboxed` tenancy on the hosting cluster:
  - claim workloads run only in the per-claim host namespaces under the provider's `hostNamespacePrefix`. The prefix is dedicated to that provider, and no namespace under it may be the watched namespace, the controller's namespace, `--acp-runtime-namespace`, the agent-host namespace or a credential namespace. The operator grants the controller read-only access to Pods and Services there;
  - an admission policy shipped with the chart, bound to those namespaces, refuses any Pod whose `runtimeClassName` doesn't name a handler in `--environment-sandboxed-runtime-handlers`, so an unsandboxed Pod is stopped before it runs. The flag has no default, and the controller refuses to start with `runc` or an empty value in it;
  - core still watches every Pod in those namespaces for as long as their claims run, because the agent may create Pods after Ready (under `Virtual`, through the synced API). A Pod that got past admission without an allowlisted handler fails its claim and tears it down, and so does a Ready claim with no Pods in its namespace.
- **Conformance freshness.** A class is `Ready=False` unless its provider's conformance report covers the class's isolation level, its addressing and its required features at the provider's current adapter image digest and version.

A failed check fails the claim with `EnvironmentFailed`, ends any session that could reach it, tears it down, and counts in `orka_environment_isolation_violations_total`.

**One conformance suite per level,** in the module, run from inside the environment:

| Applies to | Must prove |
| --- | --- |
| Every level | A caller without claim A's credential, such as another Task's Pod, reaches nothing of claim A; claim A's credential is refused at claim B; the credential is revoked at release and when the claim is being deleted; the size is enforced; the lease and `maxLifetime` are enforced by the adapter itself; egress is denied except the class's `egress`; no route to the Orka namespace or controller; orphans are swept; unadmitted claims are ignored; idempotent by claim UID |
| `Dedicated` addressing | Every endpoint address serves only this claim's environment and is inside `endpointCIDRs` |
| `Authenticated` addressing | The address serves only the provider's service and is inside `endpointCIDRs`; with no credential, or with claim B's, nothing of claim A is reachable there, and claim A's credential reaches nothing of claim B's |
| Every level | Connection files reach each endpoint only through its reported addresses |
| Every level that runs Pods | The cloud metadata endpoint and node credentials are unreachable; hostPath, hostNetwork, hostPID and privileged are denied |
| `TargetNamespace` | Namespace-only RBAC (no cluster-scoped verbs, no `escalate`, `bind` or `impersonate`); a ResourceQuota and LimitRange the claim can't edit; default-deny between claim namespaces; the API server identity differs from the host's |
| `TargetCluster` | The credential is bound to that cluster only; no cloud credential is readable with the granted RBAC; the cluster is deleted at release |
| `Virtual` | The host API is unreachable from inside; control-plane and syncer pods are placed per `dataPlane`; the syncer's host ServiceAccount is limited to its own host namespace; synced Pods carry the required runtime class and `spec.nodeName` can't bypass placement; host quota isn't editable |
| `HostSandboxed`, `Sandboxed` | Every agent-reachable Pod runs under an allowlisted handler; no ServiceAccount token is mounted; the agent can't create or change objects in another claim's host namespace |
| `None` (hosted) | The endpoint isn't in the hosting cluster; provider-held credentials never reach the agent |
| `HostNamespace`, `HostShared` | The same suites minus the property given up, recorded as a waiver in class status |

### 10. Delegation, Agents and monitors (D11)

- **Delegation.** A child Task's `spec.environments` must be a subset of its parent's frozen policy, checked against the coordination parent that provenance admission verifies:
  - every class it names, in `claims` or `allowedClasses`, is in the parent's;
  - its `maxLeaseSeconds` is no larger than the parent's, so each claim's cap is inherited;
  - `maxConcurrent` is conserved across the tree: the open claims of every Task under one coordination root, counted in the ledger by root UID, never exceed the root's `maxConcurrent`.

  A child never queues while its tree holds claims (section 3).
- **Agents.** `Agent.spec.runtime.ceiling.environments` (`allowedClasses`, `maxConcurrent`) is checked at preflight, before any claim is reserved, and re-checked against the live ceiling until the Task starts, as for the rest of [ADR 0048](0048-agent-runtime-ceilings.md)'s ceiling. The ceiling is decoded strictly, and an older controller that meets a ceiling field it doesn't know can't list any Agent ([#1035](https://github.com/orka-agents/orka/issues/1035)). So this slice lands only after [#1035](https://github.com/orka-agents/orka/issues/1035) makes that failure per object, and rolling back past it needs `ceiling.environments` removed from every Agent first.
- **Monitors.** `RepositoryMonitor.spec.environments.roles` maps a monitor role to its classes and limits. This record defines `implement` and `repair`; the runtime-verification record adds its verifier role the same way. The `use` check runs when the monitor is written: in the API for the person, and in class-use admission for direct writes (section 2), and the policy is frozen per review, as [#1583](https://github.com/orka-agents/orka/pull/1583) proposes for validation settings. A monitor keeps at most one Task waiting for environments, as ADR 0079 caps budget waits per monitor.
- **Offline validation stays offline.** `spec.validation` ([ADR 0038](0038-repository-monitor-repair-validation.md)) gets no environments and stays deny-all. A stage that needs an environment, such as runtime verification or [#1069](https://github.com/orka-agents/orka/issues/1069)'s cluster-backed checks, claims one through `Task.spec.environments` on its own Task, decided in its own record. [#1069](https://github.com/orka-agents/orka/issues/1069)'s design puts its cluster on `spec.validation.cluster`, which this rules out, so its cluster-backed checks move to a Task of their own that claims a `TargetCluster` environment, and its AKS kinds become that provider (Alternatives considered).

### 11. Provider capabilities for consumers: `deploy-revision`, `observe`, `reset`

Consumers that run a change and keep evidence of what it did need three things from a provider beyond a leased endpoint. Each is an optional provider feature, admitted by capability, never by provider name:

- a class lists it in `requiredFeatures`, which freezes it into the profile hash;
- the class is Ready only if its provider advertises the feature and its conformance report covers it at the current adapter version;
- a claim may use a feature only if its class requires it.

The features:

- **`deploy-revision`**: the provider installs one exact revision into the environment before reporting Ready.
  - The input is core-written in `spec.revision`: the repository, the commit, and one digest-addressed artifact (a source archive, or an image built from that commit).
  - It is derived only from the Task's own frozen `spec.workspace` revision, never from a free-form value, so the capability can't make Orka fetch another repository with its read credential. `spec.workspace` may name a branch or ref, which the clone resolves only after the claims are Ready, so a Task with a `deploy-revision` class must name a full commit SHA, or it fails at preflight with `EnvironmentRevisionUnresolved`.
  - Git read and publication credentials stay in Orka. How the artifact is produced, and who builds an image, is the consumer's record to decide.
  - The provider reports the digest it installed. Core marks the claim Ready only when it equals the requested one, and fails it otherwise.
- **`observe`**: the provider returns environment-side records, such as access logs, Kubernetes events and statement logs, for a time window core asks for.
  - The adapter uploads them as a bounded, digest-addressed bundle bound to the claim UID, to a new controller endpoint that authenticates the provider's registered ServiceAccount. It isn't the Task-worker internal API, which accepts callers only from the Task's own namespace.
  - Core stores the bundle as provider-sourced evidence of the owning Task, and applies the claim's exact-match redaction set.
  - Conformance proves the bundle never holds the claim's credential or another claim's records.
- **`reset`**: the provider returns the environment to the class's initial state within one claim.
  - Core raises `spec.resetGeneration` together with `spec.credentialGeneration`. The claim is `Resetting`, not Ready, until the adapter reports the same reset generation.
  - The lease and the pinned addresses don't change; a reset that changes them is a failed re-delivery.
  - Conformance proves that state written before a reset is gone after it, the old credential is refused, and no other claim is touched.

Agents never call these directly. Core triggers them for a consumer that a later record defines. This record defines the features, their claim fields and their conformance, and nothing in it triggers `observe` or `reset` yet. They ship in a slice of their own, with their conformance, before that consumer's first slice. Slice 1 only reserves the names: a class requiring one stays `Ready=False` until that slice lands.

**What a consumer can rely on:**

- a class-based requisition with typed refusals;
- an exact revision deployed by the provider, without the consumer holding build or registry credentials;
- isolation that the class declares and core partly verifies;
- one identity per environment to bind evidence to: claim UID, class UID and profile hash, adapter image digest, and deployed revision digest. A Task that ran without its claims has no such identity, so its output can't stand as evidence about an environment;
- `EnvironmentUnavailable`, `EnvironmentFailed` and `EnvironmentReleased`, which never read as success;
- an audit record per claim.

### 12. Audit and observability (D12)

**One durable audit record per claim**, written at every transition: requested, admitted or denied (with the reason), Ready, rotated, reset, observed, released (with the reason: released, expired, task ended, reclaimed, drained, held), teardown stalled, deleted, and abandoned (with who). It holds:

- the Task, Session, Agent, `requestedBy`, monitor and repository;
- the consumer group, class UID and profile hash, isolation level, provider and adapter image digest;
- pinned endpoints, size, lease, the borrowed flag, the reservation and settled charges;
- the deployed revision digest, where there is one;
- the purpose, marked as requester-written.

It never holds a credential or a Secret name.

**Ordering.** The admission record is durable before a claim is set to `desiredState: Ready` (section 3, step 5), so nothing is provisioned unrecorded. Release, teardown and abandon never wait for an audit write. If one fails, they proceed, and the transition goes into the claim's audit slot in the ledger (section 3), where it survives the claim and a restart, and is retried until it lands.

- Only the admission record carries the full detail, and it is durable before the claim is Ready, so it never waits in a slot. Later records are transitions keyed by claim UID.
- A slot holds the claim, class and pool UIDs, the latest transition and its reason as enums, timestamps, settled charges, and a digest of anything else, such as who abandoned the claim. When it lands, the record is completed from the admission record and, if they still exist, the claim and its Task.
- Transitions during an outage coalesce into the slot, so the record keeps the final state and charges, not every step in between. A storage outage therefore can't keep a paid environment alive or lose a claim's final record. While every slot is held, nothing new is admitted.
- Requested and denied records come before admission and get no slot. If one can't be written, a request waits (holding nothing, section 3), and a denial still fails its Task, whose status keeps the typed reason.

**Where it lives.** An optional storage family, `environments.v1`, announced through `storagev1.ProviderInfo.Capabilities` ([ADR 0067](0067-code-comment-decisions-storage.md)), with no `ContractRevision` change.

- The in-tree SQLite provider implements it in slice 1, and out-of-tree adapters add it over the wire.
- It joins the export families when both the source and the destination report it, so a dataset migration between providers carries it.
- Environment admission refuses claims with `EnvironmentAuditUnavailable` when the bound storage provider doesn't report it, so no environment runs unrecorded.
- New execution event types were rejected for this, because the vocabulary is closed (`pkg/storage/v1/execution_event_vocabulary.go`) and older adapters would refuse the writes.
- The record links into the per-Task evidence record of [#1162](https://github.com/orka-agents/orka/issues/1162) when that lands.

**Also:**

- Events on the claim and its Task.
- Spans under the Task's trace.
- Metrics with bounded labels and no object names:
  - `orka_environment_admissions_total{result,reason}`;
  - `orka_environment_wait_seconds` and `orka_environment_oldest_wait_seconds`, the queue-age metric Kueue lacks;
  - `orka_environment_reserved{unit}`;
  - `orka_environment_teardown_stalled`;
  - `orka_environment_abandoned_total`;
  - `orka_environment_isolation_violations_total`.

## What this amends

- **[ADR 0021](0021-execution-workspace-domain-and-ownership.md), [ADR 0022](0022-workspace-crd-control-plane-and-agent-data-plane.md) and [ADR 0026](0026-acp-class-backed-execution-workspaces.md)**: unchanged. Environments copy their patterns in a sibling group.
- **[ADR 0024](0024-acp-execution-workspace-runtime-pools.md)**: single-session `acp-ws-*` pools with Task-scoped, NetworkPolicy-shaped workloads become the only delivery target for environments. Their admitted workload gains egress rules for the Task's claims, and releasing a claim retires the workload. The controller's parser for frozen external-workspace egress (`externalFrozenIngressTargets`) today rejects any single-peer, single-port `ipBlock` rule with `ErrStaleIdentity` and reads a second selector rule as a second proxy, so the delivery slice teaches it to tell claim egress from its controller and proxy rules.
- **[ADR 0041](0041-data-only-parked-turns.md)**: the mid-task slice, once scheduled, adds an `Environment` wait kind beside `Approval`, `Tasks` and `Timer`. The rest of 0041 stands.
- **[ADR 0048](0048-agent-runtime-ceilings.md)**: the ceiling gains `environments`, checked at preflight, after [#1035](https://github.com/orka-agents/orka/issues/1035).
- **[ADR 0063](0063-code-comment-decisions-round-1.md), "Task admission ledgers are controller-only"**: a new Lease prefix for the environment ledger joins the policy. The entry stands as recorded.
- **[ADR 0064](0064-code-comment-decisions-controller.md), "Claimants are ordered oldest first in every scope"**: it stands. Environment queues keep their own order (section 6), which can't form a cycle with the slot ledgers' order: no Task holds a slot while it waits for environment room, because the room check comes before slots, and a Task waiting for a slot isn't in an environment queue.
- **ADR 0079** (proposed, [#1533](https://github.com/orka-agents/orka/pull/1533)): environment checks and reservations join its Pending gate in the order of section 3, and its phase 2 is asked to price the environment meter and to select Tasks that hold environments whatever their type (section 7). If 0079 is accepted first, this record's slice that touches `handlePending` follows its order. If this lands first, 0079's slice inserts its room check and reservation at steps 3 and 5.
- **Task provenance admission**: slice 3 reserves the `environment.orka.ai/automation-owner` annotation to the controller, in the in-process webhook and in what an external webhook must enforce (section 6).
- **Class-use checks**: class-use admission also checks `use` on environment classes for Task writes, and is registered for RepositoryMonitor writes; the monitor API checks the person's `use` on create and update (section 2).
- **The broker, the supervisor's MCP proxy and publication**: refuse agent-originated writes, and publication of a workspace delta, that contain a delivered environment credential (section 8).
- **The shared workspace contract ([orka-workspace](https://github.com/orka-agents/orka-workspace))**: a later, capability-admitted pinned-address egress rule, so egress-gateway providers can take environments (section 8). Until then they are refused.
- **[ADR 0038](0038-repository-monitor-repair-validation.md)**: offline validation gets no environments. The delta of a repair whose Task held environments is checked for delivered values before 0038's validation Task or its capability Secret is created (section 8).

## Alternatives considered

The options for D1, D2, D3, D5, D6 and D7 are in their sections. Three more were considered for the whole design:

- **Adopt [#1069](https://github.com/orka-agents/orka/issues/1069)'s AKS kinds as they are and generalize later.** The class-and-claim split, the gate on Ready and the triple deletion guarantee are right, and this record keeps them. But AKS-specific kinds and an ARM client in core would make every later backend, such as a namespace, a vcluster, a database or a VM, another core change. AKS becomes the first out-of-tree `TargetCluster` provider instead. The managed-identity federation, ARM calls and tagged-resource sweep live in it.
- **Deliver to container Tasks first,** through a Secret volume or a fetch into the Pod. Container Tasks run in the watched namespace, where other agents can read Secrets, Pod logs and ports and create NetworkPolicies, so neither keeps one Task's credential from another's agent. Agent sessions on dedicated runtimes run outside that namespace and come first.
- **Wait for the runtime-verification design and build both together.** Environments have consumers of their own ([#1069](https://github.com/orka-agents/orka/issues/1069), [#1170](https://github.com/orka-agents/orka/issues/1170), [#542](https://github.com/orka-agents/orka/issues/542)), and verification needs a settled environment contract to build on, not the other way round.

## Impact on existing installations

- **Nothing changes unless an operator turns it on.** The environments API is off by default behind `--enable-environments`. With it off, the controller watches none of the new kinds. A Task that names environments on a controller without the API enabled fails before it starts with `EnvironmentsDisabled`; it never runs without them.
- **Prerequisites.** `--enable-environments` refuses to start without Task provenance admission, in-process or external, and class-use admission for environment classes (section 2).
- **Installed regardless:** the five CRDs, their admission policies and their admin and viewer roles, and the new optional `Task.spec.environments` field and `status.environments` list. Later slices add `Agent.spec.runtime.ceiling.environments` and `RepositoryMonitor.spec.environments`. Every CRD change is additive.
- **Flags, when enabled:**
  - `--environment-forbidden-cidrs` (unset means every claim fails);
  - `--environment-sandboxed-runtime-handlers` (no default);
  - `--environment-allow-host-exposure` (default off);
  - `--environment-wait-timeout` (10 minutes);
  - `--environment-queue-aging` (10 minutes);
  - `--environment-teardown-deadline` (1 hour);
  - `--environment-claim-workers`;
  - `--task-provenance-external-reserves-automation-owner` (default off; slice 3, below).
- **Upgrading.** Helm doesn't update CRDs, so apply the new CRDs from the target chart before upgrading the controller, as `charts/orka/README.md` describes.
- **Storage.** No `ContractRevision` change. Environments need a storage provider that reports `environments.v1`. An installation on an out-of-tree adapter needs an adapter version that does before environments are admitted.
- **Runtimes.** `supportsEnvironmentCredentials` is a new field in the `/v2/capabilities` response, and the harness client rejects response fields it doesn't know. Built-in runtime images are digest-pinned with the controller, so the controller ships first. External `runtimeRef` runtimes never receive environments. Providers whose workloads use the host-name egress allowlist can't take environments until the pinned-address change to the shared workspace contract.
- **Provenance admission (slice 3).** With environments enabled, provenance admission refuses the new `environment.orka.ai/automation-owner` annotation on any Task write the controller doesn't make. The annotation is new, so nothing created today is refused. An installation using the external provenance webhook needs one that enforces the same rule, and asserts it with `--task-provenance-external-reserves-automation-owner`; until then, consumer groups ignore automation owners.
- **Tasks with environments** can't set `spec.schedule` or `spec.sessionRef` and can't park until Session scope exists (section 2). Nothing that exists today names environments, so nothing existing is refused.
- **Rolling back.**
  - An older controller ignores `spec.environments` and would run such a Task without its environments. Before rolling back, cancel every Task that names environments and hasn't finished; the rollback runbook checks that none remain. Their claims are then `Released`.
  - Remove `ceiling.environments` from every Agent before rolling back past the ceiling slice ([#1035](https://github.com/orka-agents/orka/issues/1035)).
  - The older controller has no claim controller. Adapters still tear down at the lease and `maxLifetime` (section 5), so nothing paid outlives its lease, and a person holding the `abandon` verb can remove the finalizers of released, never-admitted or deleted claims without the controller (section 5).
  - A consumer that binds its evidence to claim identity (section 11) can't mistake a run without environments for one that used them.
- **Cluster uninstall.** Claims with finalizers block their namespace's deletion until teardown or abandon, as PVCs with finalizers do. Abandon works without the controller.

## Consequences

- Operators can offer agents Kubernetes APIs, databases, previews, VMs and accelerators through one contract, without core learning what any of them is. Every real provider lives out of tree and passes its suites.
- An environment's isolation is only as strong as its provider. Core verifies endpoint addresses against a positive allowlist and a fixed denylist, API server identity, hosting Pods' runtime handlers and conformance freshness. The rest rests on the operator who registers the provider.
- Only agent sessions on dedicated, Task-scoped, NetworkPolicy-shaped runtimes can use environments at first, and only with endpoint addresses that are dedicated to the claim or refuse every credential but its own. Container Tasks, egress-gateway providers, shared front-ends and Session-scoped work wait for the changes that would keep their credentials and egress as tight.
- Releasing a claim ends the session that could reach it. A lease that runs out before its Task, a reclaim from a borrowing group and a disabled provider all end the Task with `EnvironmentReleased`, never silently.
- `SessionFile` puts a scoped, short-lived credential inside the sandbox; `Brokered` and `EgressInjected` remove it, later.
- There is no money bound until ADR 0079's phase 2, or the sibling budget, prices the environment meter. Until then spend is bounded by rates, rolling daily hours, leases and release at Task end.
- A provider that can't tear down holds its pool's capacity until a person abandons its claims.
- A Task waiting for environments holds nothing. A Task whose environments are being provisioned holds its slots and reservations. A refusal after room was checked releases everything before any adapter has started.
- An aged multi-pool set blocks the pools it touches until it fits, which can leave capacity idle in the meantime.
- New surfaces: five CRDs and their policies, a Go module, a Task field and status list, Task conditions and reasons, a harness capability and operation, a provider upload endpoint, a storage family, a provenance check, refusal checks in the MCP proxy, the broker and the publication path, a host-namespace admission policy, nine flags and seven metrics.
- A Task with environments can't park, run on a schedule or join a Session until Session scope exists.

## Open questions

1. **Keep the Task when a claim is released early.** Moving a running session to a fresh workload without the released claim's egress, data-only as ADR 0041 continues work, would let a Task outlive a lease or a reclaim. Is it worth building?
2. **Session scope and mid-task requests.** Claims that span a Session's Tasks need an owner that outlives one Task, a lease that survives parked turns without paying for idle time, and delivery to a workload that resumes. Mid-task requests through parked turns depend on it.
3. **Source archives and images for `deploy-revision`.** Should Orka produce source archives from its clean-room workspace, run a confined build Task for images, or let the provider build from the archive? The consumer's record decides. This record fixes only that the input is digest-bound and derived from the Task's frozen revision.
4. **Warm capacity.** Prewarmed environments cut latency, and someone has to pay for idle capacity. Any warm capacity should count against pool capacity and have a pause switch.
5. **Pool capacity across installations.** Each installation sizes its own pools. Should a provider be able to report its remaining capacity, so pools across installations don't promise more than it has?
6. **TLS for the controller-to-supervisor channel,** which would protect environment credentials and the pool's own bootstrap credentials alike.
7. **Container Tasks.** Which namespace hosts Jobs that hold environments, and how their output is redacted before it can be read.
8. **Transformed credentials.** Exact-value refusal can't catch a value the agent encodes or splits. Is a per-claim egress gateway that holds the credential (`EgressInjected`) the right default for providers that can support it, rather than `SessionFile`?

## Slices

One pull request each, in order. "New issue needed" marks work no issue covers. Slices 1 and 2 ship in one release, and `--enable-environments` isn't documented for use until slice 2 lands.

- [ ] This record.
- [ ] API and lifecycle: the module, the five kinds, the admission policies and roles, the startup prerequisites, `Task.spec.environments`, the ledger and the Pending gate with pool capacity and per-Task limits, the core isolation checks and the host-namespace admission policy, the no-parking and no-schedule rules, leases, notice, release, reclamation, abandon, credential namespaces, the `environments.v1` storage family for SQLite, and the fake provider and conformance suites. Every Task with environments still fails with `EnvironmentDeliveryUnsupported`: new issue needed.
- [ ] ACP delivery on single-session, Task-scoped, NetworkPolicy-shaped pools: pinned egress and the frozen-egress parser change, the `supportsEnvironmentCredentials` capability and its fenced operation with the notice file, ending the session on release, and the refusal checks in the MCP proxy, the broker and publication: new issue needed.
- [ ] Consumer groups and fairness: nominal and borrowing quota, borrowed reclaim, decayed usage, aging across pools, the oldest-wait metric, and the controller-reserved automation-owner annotation: new issue needed.
- [ ] Monitors and delegation: the per-role monitor policy, the `use` checks on monitor writes in the API and in admission, the policy's freeze, subset, conservation and the tree rule: new issue needed.
- [ ] Agent ceilings for environments, after [#1035](https://github.com/orka-agents/orka/issues/1035): new issue needed.
- [ ] Provider capabilities `deploy-revision`, `observe` and `reset`, with conformance, for the runtime-verification record: new issue needed.
- [ ] In [orka-workspace](https://github.com/orka-agents/orka-workspace): a capability-admitted pinned-address egress rule, then environments for egress-gateway providers: new issue needed.
- [ ] Container Task delivery in a namespace without worker bindings: new issue needed.
- [ ] `Brokered` and `EgressInjected` delivery, which also serve `Shared` addressing: new issue needed.
- [ ] Spend through ADR 0079's phase 2, after [#159](https://github.com/orka-agents/orka/issues/159), or the sibling budget.
- [ ] Later, after open question 2: Session scope and mid-task requests through parked turns.
- [ ] Out of tree, alongside the ACP slice: a target-cluster namespace provider with `Authenticated` addressing in its own repository, passing its suites. Then AKS as a `TargetCluster` provider for [#1069](https://github.com/orka-agents/orka/issues/1069), and later `HostSandboxed` providers, hosted-sandbox adapters and previews.
