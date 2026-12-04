# 75. A RepositoryMonitor's history belongs to its repository and branch, and is discarded only on request

Date: 2026-12-04

## Status

Proposed. Changes the `UpsertRepositoryMonitor` obligation in the `orka.storage.v1` state
contract and raises `storagev1.ContractRevision`. The cluster-rebuild case, where a whole
dataset moves to a new installation, is covered by
[ADR 0076](0076-adopt-dataset-from-lost-installation.md). This record covers the monitor-level
identity that a rebuild, a restore, or a delete and re-apply all run into.

## Context

The RepositoryMonitor reconciler writes the monitor's store record on every reconcile, before
any run and even while the monitor is suspended (`RepositoryMonitorReconciler.Reconcile`). The
SQLite adapter compares the stored UID, repo URL, owner, repository and branch with the live
object (`repositoryMonitorIdentityChanged` in `internal/store/sqlite/monitor_store.go`). If any
of them differ, `upsertRepositoryMonitorWrite` calls `deleteRepositoryMonitorDependentState`,
which removes runs, items, work actions, action and review records, review publish records,
command events, implementation and repair jobs, monitor events, and every GitHub mutation
record except recorded readiness statuses. When the object is gone,
`RepositoryMonitorReconciler.getRepositoryMonitor` calls `DeleteRepositoryMonitor`, which
removes the same state at once.

The shared suite requires the wipe: "monitor identity owns dependent state" in
`pkg/storage/v1/storagetest/workflows.go` checks that a UID change drops earlier runs. It has no
case for a repository or branch change, so the other identity fields are untested.

A Kubernetes UID is the wrong owner for this history:

- A recreated object always has a new UID. Deleting and re-applying a monitor, restoring a
  store, or pointing a rebuilt cluster at an existing store all look like a new monitor.
- With external storage (#512) the store outlives the cluster. After a rebuild, every monitor
  changes UID at once, the first time the new controller reconciles it. A deployment that
  applies monitors before the controller is up can't avoid that reconcile, so the only way to
  keep history today is to stop the controller and edit the adapter's tables by hand.
- The history is what stops a monitor repeating work. Without it, every pull request in scope
  is reviewed again (each item's `LastReviewedHeadSHA` is gone), repair budgets restart
  (`RepositoryMonitorReconciler.repositoryMonitorRepairPolicy` counts the deleted repair jobs and
  `update_branch` mutation records), and
  `RepositoryMonitorReconciler.repositoryMonitorGitHubReviewMarkerTrustedByStore` no longer
  trusts Orka's own review marker, so a duplicate review can be published for the same head
  after review Tasks have already run.

The history describes GitHub state for one repository and branch. That, with the monitor's
namespace and name, is its identity. The UID only says whether the live object is the one that
wrote it.

## Options considered

**How an operator keeps history across a UID change**

1. *Adopt automatically when repository and branch match.* No operator action, but a monitor
   deleted on purpose to start clean would silently inherit everything, and nothing ties the
   adoption to the history the operator meant.
2. *A spec field, `spec.history: Adopt | Discard`.* Validated by the CRD and visible in
   `kubectl explain`, but it is a standing instruction for a one-time event. Committed to a
   GitOps repository, it adopts whatever history sits under that name on every later
   recreation. It also costs a CRD change for a value that is meaningless after first use.
3. *An annotation naming the previous UID* (chosen). It acts only while the stored UID equals
   the named UID and is inert once the live UID is stored. Naming the UID ties the decision to
   one specific history, so a stale or copied annotation is harmless. No CRD change.

**What a UID-only change does without an opt-in**

1. *Discard and report.* Keeps existing flows working, but the loss still happens first and is
   only reported afterwards.
2. *Hold and report* (chosen). The controller doesn't write the store record and doesn't run
   the monitor until the operator adopts or discards. Nothing is lost while the operator
   decides, and the condition says exactly what to set.

**What deleting the object does to its history**

1. *Wipe at once* (today). A delete and re-apply never reaches the identity check, so the
   operator can't adopt.
2. *Never wipe on delete.* Safe, but history for monitors that are deleted and never recreated
   grows without bound.
3. *Detach on delete and purge after a retention period* (chosen). The record is marked
   deleted and its dependent state kept, so a re-apply within the period can adopt it. A purge
   removes detached records once the period ends. A retention of zero keeps today's immediate
   wipe.

## Decision

### History identity

- A monitor's history is owned by `(namespace, name, repoURL, owner, repository, branch)`.
  `repoURL`, `owner` and `repository` compare exactly as stored today; this record adds no URL
  normalisation.
- The stored UID records which live object owns the history now. It is not part of the
  identity.

### The store contract

`RepositoryMonitorRecord` gains two request fields and one stored field:

- `History` (`""`, `Adopt` or `Discard`) and `PreviousUID`. They carry the caller's decision and
  are never stored or returned.
- `DeletedAt *time.Time`, set when the monitor is detached.

`UpsertRepositoryMonitor` applies these rules in one transaction:

| Stored record | Request | Result |
| --- | --- | --- |
| none | any | Insert. `History` and `PreviousUID` are ignored. |
| same UID, same repository and branch | `DeletedAt` nil | Update generation and times. |
| same UID, same repository and branch | `DeletedAt` set | Detach: set `DeletedAt` if unset, keep dependent state. |
| same UID, repository or branch differs | any | Discard dependent state and replace the record. |
| different UID | `History` empty | `ErrConflict`; nothing changes. |
| different UID | `Adopt`, `PreviousUID` equals the stored UID, same repository and branch | Rewrite the UID, clear `DeletedAt`, keep dependent state. |
| different UID | `Adopt`, repository or branch differs, or `PreviousUID` differs from the stored UID | `ErrConflict`; nothing changes. |
| different UID | `Discard`, `PreviousUID` equals the stored UID | Discard dependent state and replace the record. |
| different UID | `Discard`, `PreviousUID` differs from the stored UID | `ErrConflict`; nothing changes. |

Discarding dependent state keeps today's exception: recorded readiness statuses are retained.

`DeleteRepositoryMonitor` keeps its meaning: remove the record and its dependent state now. A
new maintenance method, `PurgeRepositoryMonitors(ctx, deletedBefore time.Time) (int, error)`,
removes every detached record whose `DeletedAt` is before the cutoff, with its dependent state.

These are new mandatory obligations, so `storagev1.ContractRevision` is raised, following
[ADR 0067](0067-code-comment-decisions-storage.md) ("Contract revisions gate mandatory
obligations"), and Orka refuses an adapter that reports an older revision. The shared suite
replaces "a recreated monitor does not inherit stale history" with one case per row of the
table, plus deletion, detach, purge and readiness-status retention. `DeletedAt` joins the
`repository_monitors` export family.

The monitor state methods are not on the `orka.storage.v1` wire yet. The change that adds them
carries these fields as part of the record.

### The controller

- Two annotations, both naming the UID of the stored history:
  - `orka.ai/adopt-history-from-uid` takes over the stored history.
  - `orka.ai/discard-history-of-uid` discards the stored history and starts clean.

  Setting both, or naming a UID other than the stored one, is reported on the condition, and
  nothing is written.
- Before `UpsertRepositoryMonitor`, the reconciler reads the stored record and decides:
  - No record, or the stored UID matches the live UID with the same repository and branch:
    upsert as today.
  - Same UID with a changed repository or branch: upsert; the adapter discards, and the
    controller reports it.
  - Different UID and no annotation: hold. Don't upsert, don't run, set the condition and log
    the decision. A suspended monitor is held too.
  - Different UID and a valid annotation: upsert with `Adopt` or `Discard` and report the
    result.
- A new status condition, `HistoryReady`:
  - `True` with reason `Current`, `Adopted` or `Discarded`.
  - `False` with reason `HistoryDecisionRequired`, whose message names the stored UID, the
    stored repository and branch, whether the record is detached and since when, and the two
    annotations to choose from.
  - `False` with reason `InvalidHistoryAnnotation`, or `RepositoryChanged` for an adopt whose
    repository or branch differs.

  While `HistoryReady` is `False`, `Ready` is `False` with the same reason.
- After every adopt or discard, the reconciler writes a monitor event of type
  `history_adopted` or `history_discarded` naming the old and new UID, repository and branch,
  and for a discard the reason: `uid_changed`, `repository_changed` or `branch_changed`. The
  event is written after the discard, so it survives it.
- When the object is not found, the reconciler detaches the record (`DeletedAt` set to now)
  instead of calling `DeleteRepositoryMonitor`. A sweep on the leader, at start and then hourly,
  calls `PurgeRepositoryMonitors` with now minus the retention period.
- `--repository-monitor-history-retention` sets the retention period. The default is `168h`.
  `0` keeps today's behaviour: delete at once when the object is not found, so a re-apply
  starts clean without a hold.

### Writes from the API

The webhook and API paths that create runs, command events, work actions and mutation records
(`internal/api/github_label_webhook.go`, `internal/api/github_monitor_commands.go` and
`internal/api/monitor_handlers.go`) refuse with `409 Conflict` while the monitor's
`HistoryReady` is `False`, so nothing is attached to history whose owner is undecided.

## Consequences

- A rebuilt cluster on an existing store keeps every monitor's history with one annotation per
  monitor, and loses nothing while the operator gets to it. Applying monitors before the
  controller starts is safe.
- Deleting and re-applying a monitor within the retention period holds it until the operator
  adopts or discards. A flow that relied on a re-apply starting clean adds
  `orka.ai/discard-history-of-uid` or sets the retention to `0`. The upgrade notes say so.
- A monitor whose repository or branch changes in place still starts clean, and is now
  reported.
- Detached history stays in the store for the retention period. A record left by a monitor that
  disappeared while no controller was watching, such as one in a lost cluster that is never
  re-applied, is never detached and stays until deleted. The restore documentation from
  ADR 0076 lists it.
- Every adapter must implement the new rules and the purge method, and pass the suite at the
  new contract revision, before Orka admits it.
- The monitor REST API doesn't set these annotations; operators use `kubectl annotate`.
- The CRD doesn't validate the annotations. The condition reports a bad value, and because the
  annotation names a UID, a copied or stale one is inert.
