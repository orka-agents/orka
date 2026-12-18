# Standalone workflow runner

Run a small dependency graph against Orka's [public Task API](../../website/docs/reference/api-reference.md#tasks).
Choose the local CLI for a single operator or the [standalone Kubernetes controller](#kubernetes-controller)
for continuous reconciliation. Both use the [same engine](internal/runner/run.go) and
the same definition files. Neither changes Orka core. The examples are workflow templates,
not Kubernetes manifests.

## Local CLI

Build from the repository root on Linux or macOS. Point `ORKA_SERVER` at your controller
(HTTPS, or HTTP on loopback), set `ORKA_NAMESPACE` to its watched namespace and supply
`ORKA_TOKEN` through the environment if required. Use a test namespace where you may
create and read Tasks and read their results. The examples create real container Tasks
but use only synthetic inputs. They need no model, repository access or external accounts.

```sh
go build -o bin/workflow ./contrib/workflow
runs=$(mktemp -d)
file=contrib/workflow/examples/dependabot.yaml
bin/workflow start "$file" "$runs/update"
bin/workflow status "$file" "$runs/update"
bin/workflow approve "$file" "$runs/update" review
```

[Dependency update](examples/dependabot.yaml) checks a simulated PR and its required checks
at the same revision, then waits for `review`. Approval completes the rehearsal; it does
not merge anything. Use `decline` instead of `approve` to stop a run.

```sh
file=contrib/workflow/examples/msrc.yaml
bin/workflow start "$file" "$runs/response"
bin/workflow approve "$file" "$runs/response" accept-plan
```

[Coordinated response](examples/msrc.yaml) checks the upstream release and drafts the
handoff in parallel. The static snapshot deliberately has one outdated consumer.
`global-rollout` stays `Waiting` and `closeout` cannot be approved. Interrupt with Ctrl-C
after the first probe. To exercise the complete path, change the fixture's `cache` value
to `demo-v2` in a copy **before starting a new run**. Neither example calls IcM, Teams,
GitHub or a release system.

## Local execution and recovery

- `start FILE RUN_DIR` requires a new directory. Keep it on a private, persistent local
  filesystem. `resume FILE RUN_DIR` continues the same run. `status` reads the last saved
  snapshot without contacting Orka. `approve` and `decline` also take a pending step name.
- By default the CLI polls active Tasks and sleeps between probes. It returns on a human
  decision point, completion or error. `-once` before the command performs one pass; call
  `-once resume` from a scheduler to advance without leaving the CLI running. Exit zero can
  mean **waiting**; check the reported workflow phase. No Task runs just to keep time.
- The directory lock permits one writer. `run.json` is replaced atomically. It binds the
  exact workflow bytes, server and namespace, and keeps only step state, Task identifiers,
  deadlines and local decisions, not the bearer credential, prompts or Task outputs.
  Keep the same identity and target when resuming. Do not edit or share the run directory.
- Each new run gets a stable ID. The runner derives a Task name from that ID, the step
  name and the attempt number, then saves the intent before POST. Retrying a submission
  reuses the name. Each new probe advances the attempt. A matching name alone is not
  enough: the namespace, submission annotation and requested Task fields must match.
  Once recorded, the Task UID must match too, including on probe result reads.
- Retain Tasks throughout the recovery window. If both the saved UID and the Task are
  lost, a name can be reused. This is not exactly-once execution of external effects.
- A failed, cancelled or uncertain Task, a declined decision or a timeout stops scheduling.
  Already submitted Tasks are not undone or deleted. Interrupting the CLI also leaves
  Tasks intact. After transport errors, use `resume`, not a new `start`.

## Kubernetes controller

This prototype runs as a separate process watching **one trusted namespace**. Each
`workflow.orka.ai/v1alpha1` Workflow represents one run. Its immutable `spec` pins a
filename and SHA-256 digest, not a command, prompt or path to open. Only templates
explicitly loaded by the operator at startup may run. The [controller](controller/kubernetes.go)
uses the Workflow UID as the run ID and stores the entire checkpoint in `status`.
Each write checks the Kubernetes `resourceVersion`. Conflicting reconciles reread
state instead of overwriting another writer. No run directory or persistent volume
is needed.

### Start the controller

Build from the repository root. As a cluster administrator, install the separate
[CRD](controller/crd.yaml) once in a test cluster. It is not in the Orka chart.

```sh
go build -o bin/workflow-controller ./contrib/workflow/controller
kubectl apply -f contrib/workflow/controller/crd.yaml
kubectl wait --for=condition=Established crd/workflows.workflow.orka.ai
```

Use the intended Kubernetes context (`KUBECONFIG` or in-cluster configuration).
Set `ORKA_NAMESPACE` to the Orka namespace and `ORKA_SERVER` to the same API URL in
both shells. Supply `ORKA_TOKEN` through the environment **only to `serve`**.

```sh
bin/workflow-controller serve contrib/workflow/examples/dependabot.yaml \
  contrib/workflow/examples/msrc.yaml
```

### Submit and decide

In another shell, submit the exact same file. Use a different run name for each
execution. Inspect `status.steps` and the referenced Orka Tasks before deciding.

```sh
file=contrib/workflow/examples/dependabot.yaml
bin/workflow-controller submit "$file" update-demo
kubectl -n "$ORKA_NAMESPACE" get workflows.workflow.orka.ai
kubectl -n "$ORKA_NAMESPACE" get workflows.workflow.orka.ai update-demo -o yaml
```

When `review` reaches `AwaitingApproval`, pass the `metadata.resourceVersion` from
**the snapshot you reviewed**. Replace `approve` with `decline` to stop the run.
A changed version or template requires a fresh review. The decision records the
Kubernetes username from `SelfSubjectReview` and a timestamp.

```sh
bin/workflow-controller approve "$file" update-demo review '<resourceVersion>'
```

A successful `submit` only means Kubernetes accepted the object. An unregistered
filename or digest results in `Rejected` with reason `TemplateNotLoaded` and no Task.
For active runs retain the original files, endpoint, namespace, identity and Tasks.
Use identical template sets on all replicas. The process reads files and the token
at startup; restart it to change them. Stopping the controller does not cancel
submitted Tasks. Deleting a Workflow does not delete its Tasks.

### Trust boundary

- The controller needs `get`, `list`, `watch` on `workflows` and `update` on
  `workflows/status` in the watched namespace. Its Orka identity needs Task create,
  Task and result read, and permission to use any referenced Agents.
- Submitters need `create` on `workflows` and `get` to inspect a run. **Any submitter
  can trigger every loaded template under the controller's Orka identity.** Do not
  load privileged templates or grant access across trust levels. There is no
  per-submitter identity delegation.
- Reviewers need `get` on `workflows`, `update` on `workflows/status`, and `create`
  on `selfsubjectreviews.authentication.k8s.io`. Status writers can change the entire
  checkpoint. Restrict this permission to trusted operators. Decisions are workflow
  checkpoints, not authorization to publish or deploy.

## Write another workflow

Use one YAML document with `steps` (1–32). Names start with a lowercase letter and contain
up to 23 lowercase letters, digits or hyphens. Steps can appear in any order.

- `needs: [a, b]` waits for every named predecessor. Independent steps run concurrently.
  Missing dependencies and cycles are rejected before submission. Dependencies order work;
  they do not substitute another Task's output into a prompt or command.
- `task` is a one-shot `container` (`image`, optional `command` and `args`), `ai` or
  `agent` (`agentRef: {name: ...}` and `prompt`). Use preconfigured, non-autonomous agents
  without delegation or parking. Task success describes execution, not a business verdict.
- `approval` is a prompt for a local human checkpoint. The decision records local UID
  and time. Anyone with write access to the directory can decide; this is **not** an
  authorization boundary or a substitute for release approval.
- `waitUntil` needs a `subject` identifying the exact target revision, positive `interval`
  and `timeout` durations (for example `5m` and `24h`), and a `probe` container Task.
  A trusted, read-only probe must check current evidence and emit just a JSON object on
  stdout, for example `{"subject":"app-v2","verdict":"Complete"}`. `Complete` advances;
  `Failed` stops. `Pending`, absent or malformed evidence and a different subject never
  advance the step. A failed Task is distinct from a successful probe reporting `Pending`.
  One probe runs at a time per step. Missed intervals coalesce, and the absolute deadline
  survives restarts. Size the interval for the number of Tasks your namespace can retain.

Use only trusted definitions, images and agents with read-only or safely repeatable work.
The runner does not sandbox them. Keep confidential inputs out of manifests and logs.
For a live integration replace the fixture command with a read-only adapter; the runner
has no domain-specific code. To exercise both scenarios without a controller:

```sh
make ensure-ui-embed
go test -race ./contrib/workflow/internal/runner
```

## Verify the standalone controller

From the repository root, run the integration tests on a disposable local Kubernetes API
server and etcd. They skip when `KUBEBUILDER_ASSETS` is unset. No existing cluster,
Docker daemon, credentials or external services are needed.

```sh
make ensure-ui-embed setup-envtest
KUBEBUILDER_ASSETS="$(bin/setup-envtest use -i --bin-dir "$PWD/bin" -p path)" \
  go test -race -count=1 -v ./contrib/workflow/...
```

- The [binary test](controller/binary_test.go) builds and restarts the actual process,
  verifies template pinning, and exercises submit, approve and decline under separate
  Kubernetes identities.
- Two managers without leader election start from the same version. They must hit a
  write conflict and finish the response and dependency workflows with five and two
  Tasks respectively. A partial rollout requires a second probe before closeout.
- A stale decision and a stale dispatch are refused. Deliberately restoring the status
  from before approval and replaying the decision recovers the **same** retained Task.
- For every response submission, fresh processes exit after reserving the intent,
  before saving the returned Task UID and just after saving it. Fifteen interruptions
  must still yield five Tasks.

The trial uses Orka's authenticated HTTP handlers, Kubernetes TokenReview and real
permission checks. A single author identity creates the Workflows and submits Tasks;
its permitted Agent is accepted and a different Agent is denied. A separate test
identity can update status and record decisions; the author cannot. This does **not**
solve identity delegation across different authors or confer release authority.

The harness invokes Orka's Task reconciler to create Jobs and supplies simulated Job
outcomes and probe results. It does not run worker pods or contact live services.
