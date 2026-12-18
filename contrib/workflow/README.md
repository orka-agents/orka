# Standalone workflow runner

Run a small dependency graph against Orka's [public Task API](../../website/docs/reference/api-reference.md#tasks).
This is a local, single-operator prototype, not a controller or a Kubernetes resource.
Do not `kubectl apply` the files here. No Orka installation changes are necessary.

## Try it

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

## Execution and recovery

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
- Submission intent is saved before POST. On a lost reply the same name is retried;
  conflicts must match the saved submission annotation. Once bound, the Task UID must
  match, including on probe result reads. Retain Tasks until the runner observes them.
  This is not an exactly-once guarantee for external effects.
- A failed, cancelled or uncertain Task, a declined decision or a timeout stops scheduling.
  Already submitted Tasks are not undone or deleted. Interrupting the CLI also leaves
  Tasks intact. After transport errors, use `resume`, not a new `start`.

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
go test -race ./contrib/workflow
```
