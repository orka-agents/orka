# Moving ACP decisions into the state provider

Design investigation, December 2026. Kubernetes remains authoritative today.
Changing that boundary needs a new decision to replace the Kubernetes
cutover described in [ADR 0008](../adr/0008-runtime-session-internal-store-first.md).

## What the adapter already buys us

The controller consumes [DurableControlStore](../../internal/store/control_store.go).
[NewComposite](../../internal/store/kube/store.go) combines Kubernetes control
records with provider-backed turns, outbox records and cleanup intents.
[StateProvider](../../pkg/storage/v1/provider.go) at revision 20 already
includes epoch advancement, operation receipts, Task data fences, write
watermarks and session data. Configuring a PostgreSQL provider leaves the
Kubernetes half of this composition intact.

The target is one authoritative store for ACP application decisions. Keep
Kubernetes leader election, installation identity, Task and workload intent,
pod and workspace ownership, runtime health, admission, Secrets, and physical
resource deletion in Kubernetes. Record the active application writer and
permission to mutate inside the state dataset. Keep an independent recovery
record outside that dataset so a restore cannot certify itself as current.

## Units of work

| Authority to move | Contract and invariant |
| --- | --- |
| Prompt attempts | Create once for the immutable Task UID, attempt and prompt. Check version, operation digest, execution and delivery transitions. Recovery must prove non-acceptance before resubmission. Prevent new attempts once deletion begins. |
| Session control and mutation Leases | Enforce session name and UID uniqueness, lease generation, runtime generation, lineage and cleanup tombstones. Reject a late release from a previous holder. |
| Branch claims | Preserve installation-wide repository and ref uniqueness, owner identity, verified baseline, generation and replacement-safe reclamation. |
| Publications | Bind intent and receipts to the claim and attempt. Persist the decision before the remote operation. Reconcile an ambiguous outcome before retrying. |
| External effects | Preserve request identity, digest, lease owner, expiry, response and approval linkage. Include recovery queries by Task, aggregate, runtime and pending state. |
| Turn finalization, outbox and cleanup | Move the Kubernetes checks around the existing persisted data. Within one dataset, atomically settle the turn, transcript, applicable native state, session, branch and projection readiness. Retain a durable pending step wherever a runtime or external system must first confirm completion. |

[Today's finalization](../../internal/store/kube/session_turn.go) writes the
turn and deferred projection, updates Kubernetes, then activates the
projection. Moving the checks and records together removes this repair path
for a purely local commit. A database transaction cannot make a runtime
submission, Git push, PR creation or Kubernetes deletion atomic. Those
boundaries still need intent, idempotency and recovery.

## Failure cases that decide the design

1. **Takeover and holds.** [Controller acquisition](../../internal/controller/controller_epoch.go)
   currently changes the Kubernetes epoch before [opening dataset fences](../../internal/controller/controller_epoch_durability.go).
   A delayed old write can reach storage in that gap. Define when the old
   writer is revoked. Close and drain the old dataset generation before
   declaring a takeover or hold complete. Check installation, dataset,
   generation, holder and held state in the same transaction as every
   mutation, including retries. Block admission and external dispatch while
   authority is uncertain. Prove both orderings of the race, lost replies,
   stale replicas and restore to an older watermark. An epoch mirror alone
   does not check a newly asserted hold.
2. **Task deletion.** Check live Kubernetes ownership at admission. Fence
   the Task UID in storage before cleanup can begin. Recheck its generation
   inside each write. Retain a tombstone through retries and reuse of a Task name
   with a different UID. Prove an old controller cannot resurrect a deleted attempt.
3. **Provider parity.** Put the transition rules in one shared package,
   exercise both providers through [storagetest](../../pkg/storage/v1/storagetest)
   and the wire, and validate the actual controller paths. The
   [removed test-only SQL implementation](https://github.com/orka-agents/orka/pull/1645)
   diverged from production checks. Existing SQL tables are insufficient
   evidence of behavior or a source for import.
4. **Authorization and observation.** Live authorization and cleanup must
   read authoritative state. Any Kubernetes status projections are
   informational. Restrict access by namespace in the application and keep
   sensitive data out of projections. Provide CLI diagnostics for holds,
   stuck leases, attempts awaiting recovery and pending effects.

## Dependencies outside the store

A source inventory at `bafa22ec0` found 13 production Go files in the API
and controller that directly reference these object types. Audit these paths
even when the outer Go interface stays unchanged.

| Paths under `internal/` | Dependency |
| --- | --- |
| `api/acp_artifact_authorization.go`, `api/acp_credential_broker.go`, `api/handlers.go` | Publication and session evidence used to authorize access or serve session state. |
| `controller/acp_external_effect.go`, `controller/acp_mcp_approval_recovery.go`, `controller/acp_task_finalizer.go`, `controller/acp_upgrade_drain.go` | Effect discovery, approval recovery, retirement and drain scans. |
| `controller/agent_runtime_recovery.go`, `controller/agent_runtime_recovery_enrollment.go`, `controller/runtime_pool_boot_witness.go`, `controller/runtime_pool_controller.go` | Recovery and runtime ownership evidence. |
| `controller/agent_execution_snapshot_retention.go`, `controller/acp_workspace_retention.go` | Snapshot liveness and a workspace retention Lease with a RuntimeSessionControl owner reference. Replace that owner or explicitly reconcile its lifetime before removing the CRD. |

## Proposed sequence

1. Agree on the takeover, hold, deletion and replay guarantees. Move direct
   reads behind typed queries. Add conformance and fault tests against the
   current Kubernetes implementation, including the mixed-version and
   ambiguous-write cases from [the interlock experiment](https://github.com/orka-agents/orka/pull/1218#issuecomment-7033680011).
2. Prototype a complete turn with a real Task, acquired session, delivery
   and cleanup on a disposable dataset. Define a new state contract revision,
   provider capabilities, envelope and receipt handling, wire mappings,
   migrations, export and import for SQLite and PostgreSQL. Preserve
   compatibility checks so an older provider cannot silently ignore a fence.
3. Exercise crash recovery with both providers. Compare end-to-end queue
   to submission and accepted to terminal latency, p95 and p99, concurrent
   independent and contested sessions, requests per turn, database lock
   wait, takeover time, hold latency and backlog drain. Require no duplicate
   effects, missing receipts, stale commits or unsafe cleanup.
4. Drain dispatch and reconcile pending submissions. Stop old writers and
   block mixed-version startup. Freeze a consistent source, import by
   immutable identity, verify counts, digests, references, leases, pending
   work and recovery cursors. Record the dataset and generation selected
   for cutover. Rehearse restart after each step. Keep one writable
   authority throughout.
5. Before the first new authoritative write, rollback can reopen the frozen
   source under a new fence. After that point, require a verified reverse
   migration under a fresh drain or recover forward. Re-enabling stale CRDs
   can repeat a prompt or an external effect. Retire old watches, RBAC,
   finalizers and CRDs only after all consumers have switched.

## Trade-offs

Independent records can progress concurrently on PostgreSQL. SQLite can
remove network round trips while still serializing writes. A busy session
or repository ref must remain ordered on either provider. The application
takes on schema and index maintenance, namespace isolation, explicit
retention and operator visibility. A slow or unavailable state provider
can now stop control operations that previously needed only Kubernetes.
Backups, failover, restored-dataset detection and cross-system reconciliation
become part of the execution safety boundary.

## Work to coordinate

[The ACP v2 implementation](https://github.com/orka-agents/orka/pull/306)
and [the timing instrumentation](https://github.com/orka-agents/orka/pull/1200)
give us a starting point for workload and recovery tests. Use the latter
to check the effect on queue-to-submission time on a real cluster.
[The interlock draft](https://github.com/orka-agents/orka/pull/1218)
reduces reacquisition across consecutive operations. The local batching
experiment shares an acquisition only among callers already waiting when it
completes. They touch the same acquisition, release and dispatcher paths.
At the December 17 check, the draft at `9e50d654f` shared 12 production
files with this experiment, including both dispatcher entry points and
the Kubernetes epoch implementation. Review both mechanisms together and
run the mixed-version takeover test before enabling reuse across calls.
A controller that does not know how to request a handoff must still be
able to take over.

Include [stale-attempt recovery](https://github.com/orka-agents/orka/pull/1639)
in the provider acceptance suite. The open change at `b6fdd755e` shares
the dispatcher file. Its backoff behavior is independent of the choice of
authority. Keep recovery policy and decisions about acceptance by external
systems in a shared layer. Make the provider enforce the preconditions, atomic updates, identity constraints
and replay outcomes that support those decisions.

## First implementation milestone

Take one complete prompt on an existing session from queue to durable
terminal projection on a disposable state dataset. Measure a normal turn,
a duplicate submission, a crash after commit before the reply and a
takeover during settlement. Route the test through the real storage client,
including the provider wire protocol. Keep the prototype out of live
reconciliation. Use those results to decide the new contract and whether
to proceed with the remaining record families.

A minimal PostgreSQL transaction experiment can isolate the cost of one
decision. Let independent operations take a shared lock on a dataset guard,
check the writer and hold, compare and swap one versioned record and append
a receipt. A generation change needs an incompatible lock. The existing
[PostgreSQL provider](https://github.com/orka-agents/orka-storage-postgres)
already uses the shared and exclusive dataset lock pattern for epoch
advancement. It still needs the application operations, hold check and
recovery queries above. See [the measurements](acp-control-benchmarks.md)
for the limits of this experiment.

## A shorter-term option for prompt reads

The Kubernetes implementation already gives each prompt a name derived
from the hash of its logical ID. A direct GET alone can overlook a second
object with the same ID and hash label. The regular lookup correctly
rejects this ambiguity. In a single watched namespace, an enforced rule
binding the name to the label would make two matches impossible. Both
would require the same Kubernetes name. The read must still check the
exact ID, name and expected label. Admission does not compute the digest.

An isolated test used a deny binding for creates and updates, including
the status subresource. New aliases and label changes failed. An alias
created before the rule remained visible and the duplicate check still
failed. The test removed only its own fixture and verified agreement on
object metadata, spec and status before timing the fast path.

A real system must first establish continuous enforcement for all writers
and API servers, including during restores and mixed-version upgrades.
Drain writes and audit existing objects, including missing labels, aliases
and identity mismatches. Reconcile conflicts from evidence. Keep list
reads if these conditions cannot be guaranteed. A single dry-run denial
cannot prove continuous enforcement. A provider with an authoritative
unique key could enforce this property in the same transaction as the
write. The [timings](acp-control-benchmarks.md) illustrate the potential
gain. The admission experiment is separate from the review candidate.
