# Standalone workflow runner

The CLI and controller share a [runner](internal/runner/run.go) and use Orka's
[public Task API](../../website/docs/reference/api-reference.md#tasks). The CLI uses a
local directory. The controller watches one trusted namespace and uses Workflow status.
Neither changes Orka core. Choose one mode per run.

Build from the repository root on Linux or macOS. Set `ORKA_SERVER` to the Orka URL
(HTTPS, or HTTP on loopback) and `ORKA_NAMESPACE` to its watched test namespace.
The examples create real container Tasks with synthetic data. They need no model,
repository access, IcM, Teams, GitHub or release system.

## Local CLI

Supply `ORKA_TOKEN` through the environment if required. You need Task create, Task
and result read, and permission to use any referenced Agents.

```sh
go build -o bin/workflow ./contrib/workflow
runs=$(mktemp -d)
file=contrib/workflow/examples/dependabot.yaml
bin/workflow start "$file" "$runs/update"
bin/workflow status "$file" "$runs/update"
bin/workflow approve "$file" "$runs/update" review
```

[Dependency update](examples/dependabot.yaml) checks a simulated PR and its CI at the
same revision. Approval finishes the rehearsal without merging. `decline` stops a run.

```sh
file=contrib/workflow/examples/msrc.yaml
bin/workflow start "$file" "$runs/response"
bin/workflow approve "$file" "$runs/response" accept-plan
```

[Coordinated response](examples/msrc.yaml) checks publication and drafts a handoff in
parallel. One consumer stays outdated, so `global-rollout` waits and `closeout` is blocked.
Interrupt after the first probe. For a complete rollout, change `cache` to `demo-v2`
in a copy of the fixture and **start a new run**.

## Local execution and recovery

`start` requires a new directory on private persistent storage. Keep it intact: anyone
with write access can decide approvals. A directory lock protects atomic `run.json`
updates. `status` reads it offline. After interruption or transport errors use
`bin/workflow resume "$file" "$runs/response"` with the original file and target.

The CLI polls until a decision, completion or error. Prefix the command with `-once`
to run one pass; a scheduler can call `-once resume`. Check the phase: exit zero may
mean **waiting**. No Task runs just to keep time.

## Kubernetes controller

### Trust boundary

**Any submitter can trigger any loaded template under the controller's Orka identity.**
Use a single trust level, never privileged templates. There is no per-author delegation.
Status writers can change the entire checkpoint. Approvals are not release authorization.

| Role | Required permissions |
| --- | --- |
| Controller | `get/list/watch` workflows, `update` workflows/status; same Orka rights as the CLI |
| Submitter | `create` workflows, `get` to inspect |
| Trusted reviewer | `get` workflows, `update` workflows/status, `create` selfsubjectreviews.authentication.k8s.io |

### Start the controller

Use the intended Kubernetes context or in-cluster configuration. Have an administrator
install the separate [CRD](controller/crd.yaml) once; it's not in Orka's chart. Set
`ORKA_SERVER` and `ORKA_NAMESPACE` in both shells. Give `ORKA_TOKEN` only to `serve`.

```sh
go build -o bin/workflow-controller ./contrib/workflow/controller
kubectl apply -f contrib/workflow/controller/crd.yaml
kubectl wait --for=condition=Established crd/workflows.workflow.orka.ai
bin/workflow-controller serve contrib/workflow/examples/dependabot.yaml \
  contrib/workflow/examples/msrc.yaml
```

The [controller](controller/kubernetes.go) compiles the approved files once at startup.
Use identical files on all replicas and restart to change files or credentials. Up to
16 distinct runs reconcile concurrently. Reads use the namespace watch cache; status
writes check `resourceVersion`, so stale writers must retry before submitting work.

### Wake on Task changes (optional)

When Orka Tasks are in the **same Kubernetes cluster and namespace** as the Workflows,
start the controller with the watch instead of the polling-only command above:

```sh
bin/workflow-controller serve --watch-tasks contrib/workflow/examples/dependabot.yaml \
  contrib/workflow/examples/msrc.yaml
```

The controller's Kubernetes identity needs `list` and `watch` on `tasks.core.orka.ai`
in that namespace. These grants permit reading full Tasks; the controller requests only
metadata filtered by the `workflow.orka.ai/run-id` label. Do not grant them across trust
boundaries. The local CLI and polling-only controller need no extra permissions.

A change wakes only a run whose active Task matches the name, UID and submission marker.
The authenticated Orka API still determines completion and supplies results. Running
Tasks are polled every two seconds by default and until the optional informer syncs,
then every 30 seconds as a fallback for lost notifications or older, unlabeled Tasks.
Approval gates, probe intervals and deadlines are unchanged.

### Submit and decide

In another shell, submit the same file under a new run name. Templates are not Kubernetes
manifests. Each `workflow.orka.ai/v1alpha1` Workflow pins the basename and SHA-256 digest
in its immutable spec. `submit` only creates the object: an unknown pin results in
`Rejected` / `TemplateNotLoaded` without dispatching work.

```sh
file=contrib/workflow/examples/dependabot.yaml
bin/workflow-controller submit "$file" update-demo
kubectl -n "$ORKA_NAMESPACE" get workflows.workflow.orka.ai
kubectl -n "$ORKA_NAMESPACE" get workflows.workflow.orka.ai update-demo -o yaml
```

At `AwaitingApproval`, inspect `status.steps` and the referenced Tasks. Use `approve` or
`decline` with `metadata.resourceVersion` **from the snapshot you reviewed**. A changed
version requires fresh review. The decision records the Kubernetes username and time.

```sh
bin/workflow-controller approve "$file" update-demo review '<resourceVersion>'
```

## Write another workflow

Use one YAML document with 1–32 `steps`, in any order. Names match `[a-z][a-z0-9-]{0,22}`.
Use trusted images, agents and read-only or safely repeatable commands: the runner does
not sandbox them. Keep confidential inputs out of manifests and logs.

- `needs: [a, b]` waits for both steps, without substituting outputs. Unknown names and
  cycles fail validation. Independent steps can run concurrently.
- `task` runs a `container` (`image`, optional `command` and `args`), `ai` or `agent`
  (`agentRef.name` and `prompt`). Use non-autonomous Agents without delegation or parking.
- `approval` prompts for a decision. The CLI records local UID and time.
- `waitUntil` requires the exact revision `subject`, positive `interval` and `timeout`
  (e.g. `5m`, `24h`) and a read-only container `probe`. Emit only JSON on stdout, e.g.
  `{"subject":"app-v2","verdict":"Complete"}`. Only matching `Complete` advances.
  Matching `Failed` stops; `Pending`, missing, malformed or mismatched evidence waits.
  One probe runs per step at a time. Missed intervals coalesce; deadlines survive restart.

Keep the exact template bytes, server, namespace, identity and Tasks throughout recovery.
The checkpoint contains progress, identifiers, deadlines and decisions, not credentials,
prompts or outputs. Before POST the runner persists intent keyed by run ID (Workflow UID
on Kubernetes), step and attempt. Retries reuse the name; new probes advance the attempt.
Adoption checks namespace, submission annotation, requested fields and the recorded UID.
Losing both Task and UID permits name reuse: external effects are not exactly-once.
Failure, cancellation, uncertain outcome, decline or timeout stops scheduling. Interrupting
the runner or deleting the Workflow does not undo or delete submitted Tasks.

## Verify the standalone controller

```sh
make ensure-ui-embed setup-envtest
KUBEBUILDER_ASSETS="$(bin/setup-envtest use -i --bin-dir "$PWD/bin" -p path)" \
  go test -race -count=1 -v ./contrib/workflow/...
```

Without `KUBEBUILDER_ASSETS` the integration tests skip. They use a disposable API server,
etcd, authenticated Orka handlers and real permission checks, not Docker or live services.
The [binary test](controller/binary_test.go) covers restart, template pinning and decisions.
Two managers race without leader election; stale writes and replay must not duplicate work.
Fifteen process interruptions across five submissions must yield five Tasks. Orka creates
Jobs; worker outcomes and probe results are simulated.

`TestTaskHandoff` logs the time from a terminal Task status write being acknowledged
to receipt of the next successful Task POST. It runs the same four-step chain through
the compiled binary with and without `--watch-tasks`. Use `-run '^TestTaskHandoff$'`
with `-v -count=3` for nine samples per mode. This measures handoff, not worker time.
