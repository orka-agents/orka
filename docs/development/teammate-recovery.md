# Recover and roll back Teammates

Use this page when a store was lost or restored, a Teammate's claim is missing, or you
need an older release. [Adopt Teammates](teammates.md) covers provisioning, and
[ADR 0091](https://github.com/orka-agents/orka/blob/e68231cc977e28247f250cfc1585cb4acb6e888a/docs/adr/0091-teammates.md) explains the design.

The commands assume the Kustomize install in `orka-system` with SQLite at
`/data/orka.db`. Helm names differ. For another storage provider, use its own backup and
inspection tools.

**If a claim might be missing, stop the controller first.** After activation,
Orka reports `ClaimLost` if the claim is missing, replaced or detectably older than
the recorded state. It keeps the original status and blocks new work. This check
cannot identify all lost writes within the same epoch. Check the backup yourself.

Until you have identified the correct store, keep the recovery hold in place.
Leave suspension, finalizers, status and UIDs unchanged.

## Storage versions

| SQLite `user_version` | Teammate tables | Opened by this version |
| --- | --- | --- |
| 11 | Yes | Used as is. The provider reports `sqlite/11`. |
| 1 to 10 | No | Upgraded to 11 in one transaction, if the layout matches exactly |
| Above 11 | Unknown | Refused |

The upgrade runs when the controller opens the database, **even with Teammates disabled**.
Turning the flag off does not undo it. A release that supports only version 10 refuses a
version 11 database.

Before upgrading, Orka writes and checks a backup beside the database, named
`orka.db.pre-upgrade-*.db`. The controller log gives its path. This backup:

- is made only for a schema upgrade, not on a schedule or at every start
- has the old layout, so it contains no Teammate conversations
- is on the same volume, so copy it elsewhere

This version has no command for taking a backup on demand.

## Back up

1. Suspend every Teammate, then wait for `Suspended=True` at the current generation and
   an empty `status.activeEntryID`.
2. Stop the controller and wait until the second command lists no Pods:

   ```bash
   kubectl -n orka-system scale deployment/orka-controller-manager --replicas=0
   kubectl -n orka-system get pods -l control-plane=controller-manager
   ```

   If the controller also serves the admission webhooks, guarded writes fail while it is
   stopped. That is expected. Leave the webhooks in place.
3. Copy the whole `orka-controller-manager-store` volume. If you copy files instead, keep
   `orka.db` and any `orka.db-wal` together. Include `/data/acp-artifacts`.
4. From the same stopped period, save:
   - the `agent-execution-snapshot-key` Secret
   - the controller and admission configuration, and the image digests
   - Kubernetes state, using a method that **preserves UIDs**, such as an etcd snapshot
5. Run the checks in [Compare identities](#compare-identities) on a copy.

Exporting YAML and applying it later creates objects with new UIDs. It is a useful
record, but it cannot reconnect a conversation. Backups contain private messages, so
restrict access to them and set a retention period.

## Enable and disable

**Enable.** Complete the [adoption checks](teammates.md#before-you-enable-it) and take a
backup. Then set `--teammates-enabled` or `ORKA_TEAMMATES_ENABLED=true` on the controller,
and on a separate admission process if you run one.

**Disable.**

1. Close message admission at your ingress, including `POST /mcp`.
2. Set `spec.suspend: true` on every Teammate. Otherwise they resume by themselves when
   the feature is enabled again.
3. Wait for `Suspended=True` and check that no turn Task is still running. Do this before
   changing the flag, because it also gates turn execution.
4. Turn the flag off and restart. Keep the CRD, roles and all four Teammate webhooks.

With the flag off, Teammate routes are closed. `Ready=False` with reason `Disabled` is
normal. Deletion still works and still needs the store.

`Suspended=True` does not prove that a claim exists. With the flag off, a Teammate with
no claim reports it too. Always check `status.claimGeneration` as well.

## Compare identities

Names prove nothing here, because a replacement can have the same name. Compare UIDs.

Record what Kubernetes has, and keep a copy before starting any controller:

```bash
kubectl get teammates.core.orka.ai -A -o json | jq -r '.items[]
  | [.metadata.namespace, .metadata.name, .metadata.uid,
     (.status.agentUID // "-"), (.status.serviceAccountUID // "-"),
     (.status.claimGeneration // 0), (.status.epoch // 0)] | @tsv'

kubectl get agents.core.orka.ai,serviceaccounts -A -o json | jq -r '.items[]
  | select(.metadata.annotations["orka.ai/teammate-only"] == "true")
  | [.kind, .metadata.namespace, .metadata.name, .metadata.uid] | @tsv'
```

Then open a **disposable copy** of the database with `sqlite3`. Never open the live file.
Opening a copy can apply its WAL, so keep the original backup untouched. These queries
read no messages or owner details:

```sql
PRAGMA integrity_check;
PRAGMA user_version;
SELECT dataset_id FROM store_dataset;

SELECT c.namespace, c.teammate_uid, c.agent_uid, c.service_account_uid,
       c.state, c.generation, COALESCE(v.epoch, 0) AS epoch
FROM teammate_claims c
LEFT JOIN teammate_conversations v
  ON v.namespace = c.namespace AND v.teammate_uid = c.teammate_uid;

SELECT namespace, teammate_uid, entry_id, state, task_name, task_uid
FROM teammate_entries WHERE state <> 'Completed';
```

The Teammate queries fail on version 10 or earlier, which has no such tables. For each
Teammate that had a claim, require all of these:

- The namespace and Teammate UID match a claim row.
- The Agent and ServiceAccount UIDs match in the claim, saved status and live objects.
- The claim generation equals the saved `status.claimGeneration`.
- The epoch is not lower than the saved `status.epoch`. A lower one means an older copy.

## Claim missing for an existing UID

Teammates have no heartbeat. The evidence of an earlier conversation is a saved
`status.epoch` above zero. A saved `status.claimGeneration` above zero shows that a claim
existed, even if no message was sent. If either is set and the store has no claim row for
that UID, treat the store as wrong or incomplete.

Common causes are an empty volume, the wrong volume, or a pre-upgrade backup. Restoring a
version 10 backup under this version upgrades it again with **empty** Teammate tables.

1. Stop the controller. Save the Teammate objects and the current volume.
2. Read what Orka last recorded about the dataset:

   ```bash
   kubectl -n orka-system get controllerepochs.core.orka.ai -o yaml
   ```

   Compare `status.storageEpochs[].datasetId` with `dataset_id` in each candidate copy.
   `status.storageRecovery` explains any hold.
3. Find a copy that passes every check above, then [restore it](#restore).

**If no copy has the claim**, tell the owner and keep the affected Teammate isolated.
Orka cannot rebuild the conversation or prove that private records were purged.
Deleting an activated Teammate with a lost claim leaves it in `Terminating` with
`ClaimLost`. Its finalizer stays in place unless purge was already confirmed for this
UID. Do not force deletion or reuse its Agent or ServiceAccount. Escalate the
unrecoverable data loss to the storage operator.

## Restore

Restore the database, snapshot key, configuration and Kubernetes state from the same
point. Everything written later is lost, including receipts. An owner who retries a lost
message may start a new turn.

1. Keep every controller stopped. Put back the whole volume and the matching key. Do not
   combine a database with a WAL file from another copy.
2. Compare identities again, using the restored volume and live objects.
3. Make sure every Teammate has `spec.suspend: true`.
4. Start the controller with Teammates **disabled**. In this mode it does not create
   claims.
5. Check for a storage recovery hold. A database older than its Kubernetes record
   normally raises `EpochRegressed` or `WatermarkRegressed`. A different database raises
   `DatasetChanged`. The hold blocks work across the installation.
6. Acknowledge the hold only if you chose this copy and accept the lost writes. Use the
   exact `status.storageRecovery.id`:

   ```bash
   kubectl -n orka-system annotate controllerepochs.core.orka.ai <name> \
     storage.orka.ai/recovery-acknowledged=<hold-id> --overwrite
   ```

7. Check for `ClaimLost`. Stop the controller again if you see it, or if the UIDs,
   claim generation or epoch differ from the restored database. Confirm previously
   active Teammates report `Disabled` before enabling the feature.
8. Enable the feature with every Teammate still suspended. Ask one owner to run
   `orka teammate messages <name> --all` and confirm the history.
9. Resume that Teammate and send one message. Then resume the others.

An unfinished turn is not simply run again. Orka checks its recorded Task and may mark it
interrupted.

## Replaced objects

| What changed | What to do |
| --- | --- |
| Agent or ServiceAccount has a new UID | Expect `ResourceReplaced`. Restore the original UID with Kubernetes state, or retire the Teammate and provision a new one. |
| Teammate has a new UID | It cannot read the old history. If the original Agent or ServiceAccount is still claimed, expect `InUse`. Restore the original Teammate UID, or use a new Agent and ServiceAccount. |
| Both have new UIDs | The old records stay in the store with no Teammate able to read or purge them. Treat that database and its backups as private data. |

History never moves to a replacement.

## Teammate stuck in `Terminating`

The finalizer `core.orka.ai/teammate-inbox` stays until private records are gone. Never
remove it by hand or disable admission to do so. Read the `Ready` condition:

| Reason | What to do |
| --- | --- |
| `StoreUnavailable`, `StorageHeld` | Restore the store or resolve the hold. |
| `ControllerNotReady` | Check for a storage recovery hold and that one controller is running. |
| `TurnSettling` | Wait for the turn's execution to settle. |
| `TaskConflict`, `Retiring` | Follow the condition message. It names a Task or PromptAttempt that needs attention. |

Cleanup continues after the cause is fixed.

## Roll back to an older release

An older release that does not support schema version 11 needs a database it does support.
Never lower `user_version` or drop the Teammate tables.

1. Disable the feature as described above. Back up version 11, because it is the only copy
   of the conversations if you upgrade again.
2. Stop every controller. Remove turn Tasks and any results that are still readable, and
   delete the RoleBindings for each dedicated ServiceAccount.
3. Restore the older database with its key, configuration and Kubernetes state. Follow
   the [offline restore](../../website/docs/operations/upgrading.md).
4. Remove the Teammate settings from the older controller. An unknown flag stops it from
   starting: `--teammates-enabled`, `--teammate-owners`, `--teammate-evidence-callers`,
   `--oidc-personal-sign-in-claim` and `--oidc-personal-sign-in-value`.
5. Keep ordinary users and producers off the dedicated Agents.

The older admission process may not serve the Teammate webhooks. If they stay installed,
writes they cover fail, including writes to ordinary RepositoryMonitors and
RepositoryScans. Removing them removes the protection. If you cannot keep that protection
another way, **do not downgrade in place**.

Teammate objects that remain in the cluster have no controller on the older release.
Leave them and their finalizers alone. To upgrade again, restore the version 11 database
with its matching Kubernetes state *before* enabling Teammates. Upgrading the older
database instead produces the missing claims described above.
