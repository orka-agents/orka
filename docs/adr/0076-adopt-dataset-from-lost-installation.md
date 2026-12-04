# 76. Adopt a dataset from a lost installation

Date: 2026-12-04

## Status

Proposed. Adds one explicit exception to the installation binding described in
`docs/development/storage-contracts.md` ("Installation binding"): a new installation may take
over a dataset from an installation that no longer runs. The installation identity recorded in
[ADR 0067](0067-code-comment-decisions-storage.md) ("Installation identity is the
ControllerEpoch object UID") does not change. RepositoryMonitor history after a rebuild is
[ADR 0075](0075-repository-monitor-history-identity.md); this record covers the dataset, the
controller epoch and detecting a restore that came back earlier than requested. Addresses
#1499.

## Context

A dataset on an external storage adapter belongs to the installation that first advanced its
controller epoch. The installation ID is the UID of the ControllerEpoch object
(`kube.Store.ControllerEpochInstallationID`). A rebuilt cluster creates a new ControllerEpoch,
so it has a new installation ID, and its first takeover fails:

```
advance the controller epoch of dataset <id>: dataset belongs to installation "<old>", not "<new>"
```

Three things stand in the way of a supported recovery:

- The SQLite `AdvanceControllerEpoch` returns a `FencedError`, which matches `ErrConflict`.
  `definiteEpochStorageError` treats that as final, so the controller exits instead of raising
  a recovery hold. The hold reasons are only `EpochRegressed`, `WatermarkRegressed`,
  `DatasetChanged` and `UnsafeSwitch`.
- Every bind mode (`fresh`, `embedded`, `migrated`, `adopt`, `rebind`) refuses a dataset that
  another installation owns, and `pkg/storage/v1/storagetest/binding.go` requires it.
  `DetachDatasetBinding` keeps the installation ID, so even a planned release can't hand a
  dataset to another installation.
- Clearing the installation is not enough. The dataset keeps the old controller epoch, and a
  new cluster's Lease starts at epoch 1. `advanceControllerEpochTx` fences any epoch below the
  stored one, and fenced records (the `branch_claims` and `external_effects` tables and
  operation receipts) carry the epoch that wrote them, which must not go backwards.

So the only path today is editing the adapter's tables while no controller writes: clear the
installation and delete the stored epoch. That bypasses the fence and checks nothing about the
old installation.

The same recovery exposes a second gap. Orka detects a dataset that lost acknowledged writes by
comparing it with `status.storageEpochs` on the ControllerEpoch. When the cluster is lost as
well, there is nothing to compare with. A database restore that came back hours earlier than
the requested point is accepted as current: the Tasks, Sessions and monitor runs written after
it are missing, with no hold and no condition.

Two facts shape the decision:

- **The dataset fence already prevents two writers.** Once a dataset records a new
  installation and an epoch above the old holder's, every advance and fenced write from the old
  installation is refused. A takeover can't corrupt the dataset. What it can do is cut off an
  installation that is still running, so the checks below exist to stop a takeover of a live
  dataset by mistake.
- **A copy of the acknowledgements inside the dataset can't detect a rollback.** A
  point-in-time restore restores that copy too, to the same point. Detecting an early restore
  needs evidence from outside the restored data.

## Decision

The contract operation is called a takeover, because `adopt` is already a bind mode with a
different meaning (an installation binding a dataset it detached).

### A takeover operation in the storage contract

`pkg/storage/v1` gets an optional capability, `takeover.v1`, with one administrative method on
a new `DatasetTakeoverStore` interface:

```go
type TakeOverDatasetRequest struct {
	DatasetID          string
	FromInstallationID string
	ToInstallationID   string
	ExpectedEpoch      ControllerEpochFence
	Epoch              ControllerEpoch
	KeyFingerprint     string
	QuietPeriod        time.Duration
}

TakeOverDataset(ctx context.Context, request TakeOverDatasetRequest) (ControllerEpochMirrorState, error)
```

In one transaction, linearizable with every other call on the dataset, the provider:

- refuses unless the dataset belongs to `FromInstallationID` (bound, detached, or recorded by
  an advance) and its stored epoch is exactly `ExpectedEpoch`, so an advance from an old
  controller that is still running aborts the takeover;
- refuses unless `Epoch.Epoch` is above the stored epoch;
- refuses a different key fingerprint when one is stored. A new installation that minted a new
  snapshot key can't read the sealed records, so the old key has to be restored first;
- unless the dataset is detached, returns `ErrNotReady` while the later of the stored epoch's
  advance time and the write watermark's `AdvancedAt` is within `QuietPeriod` of the
  provider's own clock. The provider's clock avoids skew between the two clusters;
- records `ToInstallationID` as the owner, bound, at a switch generation above the stored one,
  and advances the stored epoch to `Epoch`, with the old epoch as `Previous`.

A repeat after a lost response, when the dataset already belongs to `ToInstallationID` at
`Epoch`, returns the stored state. A takeover is an administrative binding write, like
`BindDataset`: no envelope and no fence. It needs no schema change.

`AdvanceControllerEpoch` from another installation returns an `InstallationMismatchError`. It
matches `ErrConflict`, as today's `FencedError` does, and names the owning installation, so the
controller can raise a hold without another read.

`takeover.v1` is optional, so it doesn't raise `ContractRevision`. A provider without it can't
be taken over, and the hold says so. The adapter wire gets a `TakeOverDataset` RPC.

### A hold, not an exit, when another installation owns a dataset

At takeover, an `InstallationMismatchError` raises a new recovery hold reason,
`InstallationChanged`. The hold names the dataset and the owning installation and carries the
stored epoch, the stored watermark and the dataset's last write time. Storage contract writes
and control-store changes stay refused, as for every hold.

`storage.orka.ai/recovery-acknowledged` alone does not release an `InstallationChanged` hold, so
tooling that acknowledges holds can't take a dataset over.

### The operator asks with two annotations on the ControllerEpoch

- `storage.orka.ai/takeover-from-installation: <old installation ID>` asks Orka to take over
  every dataset that installation owns and that serves one of this installation's contracts.
- `storage.orka.ai/takeover-expect-writes-after: <RFC 3339 time> | unknown` is required with
  it: the time after which the operator expects the dataset to hold writes, such as the
  requested restore point. `unknown` skips the restore check, and the skip is recorded.

The authority is the same as for releasing a recovery hold today: permission to annotate the
ControllerEpoch, together with a controller that holds the adapter's credentials. Adapters may
refuse a takeover by their own policy.

For each held dataset, the controller then:

1. refuses while a ControllerEpoch with the old installation's UID exists anywhere in this
   cluster, which catches naming the wrong installation;
2. refuses when the dataset's last write is earlier than `takeover-expect-writes-after` minus
   two watermark intervals, and raises `WatermarkRegressed` with both times. A running
   controller advances the write watermark every `DefaultWatermarkInterval` (one minute), so
   the watermark's `AdvancedAt` is the dataset's last write to within that interval. This is how
   a restore that landed earlier than requested is detected;
3. calls `TakeOverDataset` with a quiet period of ten watermark intervals, and keeps the hold
   and retries at the hold poll interval while the provider returns `ErrNotReady`. A detached
   dataset doesn't wait, since its installation released it;
4. before that call, moves its Lease forward to one above the stored epoch, and takes the
   dataset over at that epoch;
5. records the takeover in `status.storageTakeover` (old and new installation, dataset, stored
   and new epoch, the expected-writes time or `unknown`, and when), emits an event, and runs
   the normal takeover checks, which record fresh acknowledgements before the first write.

The annotations are the operator's confirmation before the first write: the hold shows what the
dataset holds before they are set.

### The Lease may move forward past a floor

`store.ControllerEpochCAS` gets a `Floor`. With a floor, `NewEpoch` must equal
`max(ExpectedEpoch+1, Floor)`, and the predecessor digest annotation records it so that crash
recovery recognizes the submitted target. Without a floor, the epoch still moves by exactly
one. Only the takeover sets a floor. Epochs stay monotonic for every fenced record.

### Other state keyed by Kubernetes UIDs is documented, not adopted

A rebuilt cluster gives every namespace and object a new UID. The restore documentation lists
each UID-keyed family and what it does on a mismatch, citing the store code:

| State | Key | After a rebuild |
| --- | --- | --- |
| RepositoryMonitor history | monitor UID, repository, branch | See ADR 0075. |
| Session lineage | Session UID, namespace UID | Refused: a recreated same-name Session never attaches to old runtime state (`sessionLineageProjectionMismatch`). |
| Native sessions | Session UID | Refused with `ErrConflict` on read (`GetSealedNativeSession`). |
| Usage records and pull request links | Task UID, namespace UID | New rows; old rows remain until usage retention. |
| Gateway events | gateway UID, external event ID | New keys; deduplication against events stored before the rebuild no longer applies. |
| Connector credentials | Connection UID | Not found for the new Connection; connections are consented again. |
| Execution snapshots, PromptAttempts, Job revocations | Task UID | Not reached by new Tasks; removed by their retention. |

### Alternatives not taken

- **Export and import into a new dataset.** The import gets a new dataset ID, no epoch and no
  installation, and `BindMigrated` binds it, so it needs no exception to the binding rules. It
  copies the whole dataset into a second one, and no provider implements `export.v1` yet. It
  remains the path for moving between providers, not for restoring in place.
- **A controller flag naming the old installation.** It needs a restart, and a flag left set
  keeps authorizing takeovers on every later start.
- **Resetting the dataset's epoch to the new Lease's epoch, or offsetting epochs.** Fenced
  records would keep higher epochs than the new holder, or every fence comparison would need
  the offset.
- **A copy of the acknowledged epoch and watermark inside the dataset.** It rolls back with the
  data.

## Consequences

- A rebuilt cluster can take over its dataset through the contract, with the same checks on
  every adapter, instead of an edit of the adapter's tables.
- Whoever can annotate the ControllerEpoch, with a controller that holds the adapter's
  credentials, can cut off a running installation after the quiet period. That is the same
  authority that releases recovery holds.
- An early restore is detected only when the operator states the expected writes time. With
  `unknown`, Orka records that the check was skipped. A witness in another failure domain, which
  would detect a rollback without operator input, stays possible as a later contract.
- The Lease epoch may jump. Code must compare epochs, never assume they are consecutive.
- State keyed by other UIDs is not carried over by this record: ADR 0075 handles monitors and
  the documentation lists the rest.
- When #512 adds a Kubernetes installation record, its UID can become the installation ID; a
  takeover then names that UID as `ToInstallationID` and nothing else changes.
