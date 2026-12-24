# Adopt and roll back Teammates

A Teammate gives one person a private, ordered conversation with a dedicated Agent.
[ADR 0091](https://github.com/orka-agents/orka/blob/e68231cc977e28247f250cfc1585cb4acb6e888a/docs/adr/0091-teammates.md) explains why. This page covers how to turn the
feature on, provision one Teammate, check it, and back out. Teammates are off by default.

The examples use `orka-system`. Replace it with the namespace your controller watches.

## Before you enable it

1. Find objects that already carry the dedication mark. Do this before installing the
   guards, and replace every object listed. A mark is trusted only if it was set at
   creation with the guards in place.

   ```bash
   kubectl get agents.core.orka.ai,serviceaccounts -A -o json |
     jq -r '.items[]
       | select(.metadata.annotations["orka.ai/teammate-only"] != null)
       | [.kind, .metadata.namespace, .metadata.name] | @tsv'
   ```

2. Install the CRDs, roles, Task provenance rules, dedication guards and their bindings.
   Validation must fail closed on create and update.
3. Confirm that the storage provider advertises `teammateInbox.v1`. Without it, a
   Teammate stays `Ready=False`. Orka never falls back to an ordinary Session.
4. Enroll the owner's exact issuer and subject, and configure the signed claim your
   issuer guarantees only for personal sign-ins. Supply `ORKA_TEAMMATE_OWNERS` as
   comma-separated `issuer#subject` pairs. Set `ORKA_OIDC_ISSUER` and `ORKA_OIDC_AUDIENCE`,
   set `ORKA_OIDC_NAMESPACE` to the watched namespace, include the owner in
   `ORKA_OIDC_ALLOWED_SUBJECTS`, and set
   `ORKA_OIDC_PERSONAL_SIGN_IN_CLAIM` and `ORKA_OIDC_PERSONAL_SIGN_IN_VALUE`.
   Use an issuer-controlled string that workload and delegated grants cannot obtain.
   If the issuer has no such claim, leave owner access disabled.
5. Check the runtime first. A dedicated built-in Claude pool needs a digest-pinned
   image, read-only workspace intent and a proxy that denies hosted tools. The
   runtime must explicitly report an empty hosted-tool list for that profile.
   The pool cannot mount skills, toolboxes or an execution workspace.
6. Start the controller with `--teammates-enabled`. If you run admission separately,
   follow [the evidence service setup](../../config/orka-admission/README.md)
   before enabling it. Both processes need the same enrollment registry.

Use the [CLI guide](../../website/docs/guides/teammate-cli.md) for the owner workflow.
The [kind acceptance guide](teammate-kind.md) describes the full deployment test.

## Schedule and history limits

SQLite counts accepted wakes over rolling one-hour and 24-hour windows using
admission time. A wake accepted a few seconds late can still count against the
next hour's limit. Leave room for that variation when choosing a schedule. For
example, use a limit of two per hour for an hourly check if the budget permits.
Skipped wakes record the reason and do not consume a turn.

When the conversation rotates, the new context starts with a journal and no
generated summary. The Teammate can request older messages within retention.
Keep standing instructions in the charter.

## Provision the dedicated resources

Create a new Agent and ServiceAccount for each Teammate. To reuse a persona, copy it to
the new Agent. Existing Tasks, scans and monitors stay on the original Agent, and no
history moves.

This example expects RepositoryMonitors named `project` and `platform`. Set the model to
one your provider serves. A cluster administrator applies this file as
`teammate-resources.yaml`:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: installation-reader
  namespace: orka-system
  annotations:
    orka.ai/teammate-only: "true"
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: installation-reader
  namespace: orka-system
rules:
- apiGroups: [core.orka.ai]
  resources: [repositorymonitors]
  resourceNames: [project, platform]
  verbs: [get]
- apiGroups: [core.orka.ai]
  resources: [repositorymonitors/items]
  resourceNames: [project, platform]
  verbs: [list]
- apiGroups: [core.orka.ai]
  resources: [monitorevents]
  verbs: [list]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: installation-reader
  namespace: orka-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: installation-reader
subjects:
- kind: ServiceAccount
  name: installation-reader
  namespace: orka-system
---
apiVersion: core.orka.ai/v1alpha1
kind: Tool
metadata:
  name: cluster-status
  namespace: orka-system
spec:
  description: Read the current cluster status summary.
  brokeredToolClass: read
  parameters:
    type: object
    properties: {}
    additionalProperties: false
  http:
    url: https://status.example.com/v1/summary
    method: GET
---
apiVersion: core.orka.ai/v1alpha1
kind: Agent
metadata:
  name: installation-reader
  namespace: orka-system
  annotations:
    orka.ai/teammate-only: "true"
spec:
  model:
    name: example-model
  systemPrompt:
    inline: Report what you can verify and say when evidence is missing.
  runtime:
    type: claude
    contractVersion: orka.harness.v2
    defaultMaxTurns: 20
    defaultAllowBash: false
    defaultAllowedTools: [cluster-status]
    ceiling:
      allowBash: false
      maxTurns: 20
      allowedTools: [cluster-status, teammate_read]
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: installation-charter
  namespace: orka-system
immutable: true
data:
  charter.md: |
    # Installation charter

    Check the listed monitors each hour. Report new failures, when they started
    and which evidence supports that. Do not propose or make changes.
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: installation-teammate-provisioner
  namespace: orka-system
rules:
- apiGroups: [""]
  resources: [serviceaccounts]
  resourceNames: [installation-reader]
  verbs: [impersonate]
- apiGroups: [core.orka.ai]
  resources: [agents]
  resourceNames: [installation-reader]
  verbs: [use]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: installation-teammate-provisioner
  namespace: orka-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: installation-teammate-provisioner
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: Group
  name: example.com:teammate-admins
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: teammate-admins
  namespace: orka-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: orka-teammate-admin-role
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: Group
  name: example.com:teammate-admins
```

The Kustomize install adds the `orka-` prefix to the ClusterRole name. Check the name if
you install another way.

The admin role alone cannot create a Teammate. Admission also requires `impersonate` on
the named ServiceAccount and `use` on the named Agent, even when general Agent use
enforcement is off. Grant both by name, as above.

## Pin the charter and create the Teammate

Compute the digest from the bytes Kubernetes stored. A local file can differ by a
trailing newline.

```bash
kubectl -n orka-system get configmap installation-charter \
  -o go-template='{{index .data "charter.md"}}' | shasum -a 256
```

Replace `<digest>` below with the 64 hex characters, and use the enrolled issuer and
subject. Save the file as `teammate.yaml`:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Teammate
metadata:
  name: installation
  namespace: orka-system
spec:
  displayName: Installation teammate
  owner:
    issuer: https://login.example.com
    subject: "4127"
    username: alex
  agentRef:
    name: installation-reader
  serviceAccountName: installation-reader
  charter:
    configMapRef: {name: installation-charter, key: charter.md}
    digest: "sha256:<digest>"
  purview:
    monitors: [project, platform]
    tools: [cluster-status]
  channels:
    maxMessagesPerSenderPerHour: 30
  wake:
    schedule: "0 * * * *"
    timeZone: UTC
    maxTurnsPerHour: 6
    maxTurnsPerDay: 48
    turnTimeout: 15m
  continuity:
    rotateAtMessages: 40
    maxAge: 168h
    retainEpochs: 4
  suspend: false
```

A member of `example.com:teammate-admins` applies it:

```bash
kubectl apply --dry-run=server -f teammate.yaml
kubectl apply -f teammate.yaml
kubectl -n orka-system wait --for=condition=Ready teammate/installation --timeout=5m
```

The owner, Agent and ServiceAccount cannot be changed later. A new owner needs a new
Teammate, which starts with no history. To change the charter, create a ConfigMap with a
new name, then update the reference and digest together.

## Check it

As a cluster administrator, check the permissions:

```bash
kubectl -n orka-system auth can-i update teammates.core.orka.ai --subresource=status \
  --as=admin@example.com --as-group=example.com:teammate-admins
kubectl -n orka-system auth can-i --list \
  --as=system:serviceaccount:orka-system:installation-reader
```

The first command must answer `no`. The second must show only the read rules above plus
your cluster's defaults for every ServiceAccount. Orka checks selected grants at
readiness. Review the full set of permissions when provisioning the account and
whenever its bindings change.

Then have the owner sign in and use `orka teammate`:

- Send a question, then retry it with the same idempotency key. Both calls return the
  same entry ID. The same key with different text returns 409.
- Read the messages. The reply links to the question.
- Sign in as someone else, then as a workload. Both must get 403 on the messages route,
  even when they can read the Teammate through Kubernetes.
- Confirm that the turn Task contains neither the question nor the reply.

If the Teammate is not ready, read its conditions:

| Symptom | What to do |
| --- | --- |
| `InUse` | Something else references the Agent or ServiceAccount, or either one is not dedicated. Create a fresh pair. Idle schedules and scans count as references. |
| Charter or reference failure | Recompute the digest from the stored ConfigMap. A deleted and recreated Agent or ServiceAccount needs explicit reprovisioning. |
| Runtime incompatible | The runtime must enforce a shell-free policy and report an explicit empty list of provider-hosted tools. Choose another runtime. Do not relax the ceiling. Codex cannot serve this profile today. |
| Storage capability missing | Restore a provider that supports `teammateInbox.v1`. |

## What the example leaves out

- **Teammates in the API editor role.** Editing Tasks must not grant control of
  someone's private conversation. Use the separate admin and viewer roles.
- **Message access through RBAC.** Neither role can read or send messages. Both can read
  the Teammate spec, which includes the owner's issuer, subject and username.
- **Status writes.** Only the controller writes status.
- **ServiceAccount tokens, Secrets and write verbs.** Orka never mints a token for this
  account. Anyone who can mint one or mount the account gets its Kubernetes permissions.
- **Attention and recent events.** The broker checks namespace-wide `list` on both
  `repositorymonitors` and `monitorworkactions` for attention, and on `monitorevents`
  for recent events. Grant only the views the charter needs. The broker limits results
  to the listed monitors. These views require no access to Tasks.
- **Event senders.** A separate ServiceAccount can signal a named subscription.
  Follow the [event setup and revocation guide](teammate-event-signals.md).
- **Shell, web, memory and coordination tools.** A turn only reads. `read` on a Tool is
  a declaration, so review where the Tool sends its arguments.
- **Delivery, delegates and autonomy.** The owner retrieves replies. The CRD rejects the
  fields reserved for later work.

## Suspend, retire or disable

**Suspend** one Teammate and wait for work to drain:

```bash
kubectl -n orka-system patch teammate installation --type=merge -p '{"spec":{"suspend":true}}'
kubectl -n orka-system wait --for=condition=Suspended teammate/installation --timeout=20m
```

The accepted patch is only a request. Work has stopped when `Suspended=True` covers the
current generation. Resuming does not replay cancelled messages or missed wakes.

**Retire** it with `kubectl -n orka-system delete teammate installation`. This
permanently deletes the conversation. If the store is unavailable, the object stays in
`Terminating`. Restore the store and let cleanup finish. Never remove the finalizer by
hand, because that leaves private records behind. Delete the dedicated Agent and
ServiceAccount yourself afterwards.

**Disable** the feature in this order:

1. Close message admission on every path. `POST /mcp` also carries
   `send_teammate_message`, so blocking only the REST messages route is not enough.
2. Suspend every Teammate and wait for `Suspended=True`.
3. Check that every turn Task has finished:

   ```bash
   kubectl get tasks.core.orka.ai -A -l orka.ai/teammate
   ```

4. Restart the controller without `--teammates-enabled`. Keep the CRD, roles, privacy
   checks, provenance rules and dedication guards installed. They still protect
   existing data, and deletion still depends on them.

## Roll back to an older release

Disabling the feature does not make the database readable by an older release. SQLite
validates its complete schema, so a release that predates the Teammate layout needs the
[offline restore](../../website/docs/operations/upgrading.md), even if you retired every
Teammate. Restore the database, key, configuration and Kubernetes state from the same
point in time. You lose all later writes.

Before starting the older controller:

1. Complete the disable steps above, then stop every controller and other writer.
2. Remove turn Tasks and any results that are still readable.
3. Delete the `installation-reader` and `installation-teammate-provisioner`
   RoleBindings, and the equivalents for every other Teammate.
4. Keep ordinary users and producers off the dedicated Agents.
5. Remove `--teammates-enabled` from the older controller's arguments.

If you cannot keep these protections in place, do not downgrade in place. A
non-SQLite provider may keep the private records dormant only if its older adapter
preserves them.

Until a compatible transfer exists, do not export a dataset that contains Teammates or
import one into a provider without `teammateInbox.v1`.
