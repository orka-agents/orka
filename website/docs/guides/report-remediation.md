---
slug: /report-remediation
description: "Reproduce a supplied report, propose one fix, and independently validate the candidate."
---

# Report-driven remediation

Report remediation uses an existing Orka installation and an operator-approved
native AI agent and execution environment. ACP agent support is not part of this
initial workflow. It does not provision cloud resources, publish
a branch, or open a pull request for the generated fix.

The workflow has three stages:

1. An agent prepares a reproduction. Trusted execution must demonstrate the
   reported problem on the recorded original source before fix generation.
2. An agent proposes one candidate patch.
3. A separate agent task assesses the candidate using original/candidate
   execution results and normal-behavior checks.

A successful agent task alone does not mean that the issue was reproduced or
fixed. Missing tools, unsupported environments, invalid checks, and incomplete
execution produce an inconclusive result. If the candidate fails validation,
the run stops and returns the candidate as unverified with feedback; it does
not automatically generate another candidate.

The workflow supports three first-class modes (`--mode` / shorthand flags):

- **`generate` (default):** Reproduce on `Original`, generate one candidate patch, and verify `Original` vs `Patched`.
- **`validate` (`--validate-only`):** Reproduce on `Original` and establish normal-behavior controls without patch generation.
- **`verify` (`--patch <diff-file>`):** Verify a caller-supplied unified diff across `Original` and `Patched` using identical frozen checks without LLM patch generation.

Optional `--checks <checks.json>` supplies a frozen check proposal directly for deterministic `validate` or `verify` runs without LLM check authoring. Remote ACP proposal clients are outside this scope.
Source-level findings do not establish unexecuted cluster, authorization, or
network behavior; missing required runtime evidence remains inconclusive.

## Evidence scopes

The supported evidence scope is **`source-harness`**: independently observed checks
against the selected source inside the confined validation harness. A `Verified` outcome
means the frozen reproduction and normal-behavior checks passed for the candidate
in that scope. Running the harness in Kubernetes does not qualify the application's
cluster, authorization, deployment, or network behavior.

**`application-runtime`** is reserved as a strict requirement for running-application
evidence, not a source-level substitute. It is unsupported in the `source-harness`
backend: requests setting `requiredEvidenceScope: "application-runtime"` fail
closed with HTTP **422** before run admission, model Tasks, or executor workloads.
Neither `generate`, `validate`, nor `verify` silently falls back to a weaker scope.

The backend selects the actual scope; report text, a model's coverage `scope`,
and agent verdicts cannot grant it. Scope is frozen with the run's authority and
bound into execution metadata and its digests. The status field `evidenceScope`
identifies that boundary even while a run is pending; it is not, on its own,
proof that any check ran. Normal Task result summaries and patch-download labels
also state the evidence level.

Older retained runs without scope metadata remain unscoped, preserve their exact
identities and digests, and are never promoted to application-runtime evidence.
Their status omits `evidenceScope`; newly completed legacy results and download
labels say the scope is unrecorded. Already published Task results are not
rewritten.

## Operator configuration

The feature is disabled by default. Enable it with `--remediation-enabled` and
select the configured native Agent with `--remediation-agent`. The Agent must
not grant tools, coordination, fallback models, or ambient memory to proposal
Tasks. Remediation uses separate Tasks for each role, not a shared conversation.
`Agent.spec.soul` must be unset: persona injection is outside the qualified
remediation role prompt and is rejected.

Use the current native AI worker image with memory opt-out support, the
general-worker image for source preparation, and the validation helper image
for independent observation. These, and the selected tool image, must be
referenced by digest. A pinned digest identifies an image; it does not prove
that an older image implements the required worker behavior.
The tool image must contain the dependencies
needed by the checks; checks do not install dependencies from the network.

Build the helper with `make docker-build-validation-helper`. Configure its
published digest with `--validation-helper-image`, and configure the tool image
and observed image identity with `--validation-tool-image` and
`--validation-tool-image-id`. Also supply the observed CRI image IDs for the
general worker and helper with `--validation-preparation-image-id` and
`--validation-helper-image-id`. A container runtime may report an image config
digest rather than the registry manifest digest; these are different identities
and must not be substituted for one another. The standard controller image needs no Git or
`prlimit` installation. Source preparation happens in the worker.
The general-worker image includes a native limit/exec helper for Git. It applies
the existing hard limits after replacing the Go process, so Go's argument and
environment allocation cannot fail under Git's 512 MiB address-space limit.
There is no fallback when the helper is missing or cannot install the limits.

The execution profile runs one confined Job per side (`Original` and `Patched`),
checking out the pinned commit in an unprivileged init container (`Patched`
applies a digest-bound `workspacedelta` tar), attaching a deny-all
`NetworkPolicy` before releasing the execution gate, optionally running a single
offline `buildCommand` into sealed `/work/shared`, and executing direct CLI/test
commands or loopback HTTP checks under the validation supervisor and seccomp
guard. Configure `--validation-network-canary` to a reachable literal IP and TCP
port outside the check container. An enforcing NetworkPolicy implementation must
block that connection from validation workloads.

Qualified workers must expose cgroup-v2 memory, CPU, PID, and swap limits to the
container. An unobservable inherited limit is not assumed to be enforced. Use
`--validation-node-selector` to select qualified nodes; its default is
`remediation.orka.ai/qualified=true`. Apply that node label only after validating
the required limits and network isolation. A runtime that cannot
prove these boundaries returns an unsupported-environment result before
executing subject code.

### Native run and model-call limits

Remediation runs have one durable active-run slot, one candidate, and a
bounded deadline beginning at submission. Queued time counts toward the
deadline. A restart, expired deadline, or missing acknowledgement does not release
the active slot; the exact prior run must settle before another starts.
The same absolute deadline is carried into mechanical backend recovery and the
native worker's request context; restarting either component cannot reset it.
Cancellation revokes the exact parent before backend recovery can continue.
Cleanup may outlive the deadline but cannot authorize another experiment.

If the coordinator loses a receipt acknowledgement, it recovers only an exact
UID and input digest already recorded by the backend. A reservation proven never
dispatched may settle without execution. A matching workload name, a deadline,
or an unknown create outcome never authorizes replacement work or slot release.

Each native role has one non-replayable **outbound model HTTP-attempt permit**.
The worker consumes it through a Pod/Job/Task-bound authenticated internal API
before sending. Consumption is persisted with the run, so a replacement Pod,
worker restart, or repeated request cannot reset it. At most ten permits may be
allocated per run; today's workflow uses three roles for validation, five for
generation, or six with a check revision. A permit may be consumed without a
successful model call; private Task results report permits consumed, not a
fabricated count of successful inferences.
This implements a maximum-ten **logical Orka model-invocation** budget with a
conservative one-native-request-per-invocation policy, not merely a stage counter.

Budgeted workers disable SDK/outer retries, redirect following, connection
replay, context-overflow retries, blank-final retries, tool loops, memory,
sessions, skills, fallback models, and ambient HTTP proxies. Compatibility API
fallback cannot send a second request: the approved endpoint must support the
provider's initial API surface.

**Gateway-internal upstream attempts are outside this logical budget.**
A gateway may retry or fan out one authorized request internally; operators must
explicitly authorize the concrete model route with that distinction understood.
If a deployment instead requires a hard physical-upstream-attempt cap, it needs
a qualified no-retry route or durable gateway-side accounting bound to the run
and role, charging each upstream retry before sending it. Native Task counts or
the permit ledger alone must not be presented as that stronger guarantee.

Keep the feature's namespace private to authorized report operators. Before
disabling the feature or changing its configured Agent/provider, worker/helper/tool
images, or validation backend settings, stop new submissions and settle active
runs, or cancel them and wait for cleanup under the original configuration.
Accepted runs freeze that authority; restarting with different authority fails
closed even when the SQLite database layout is compatible. Do not abandon active
work by replacing its images or disabling admission before cleanup completes.

Grant callers only the operations they need on the namespace-scoped virtual
resources. For example, this Role permits submission, status, cancellation,
and candidate download; bind it to the intended caller with a RoleBinding.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: report-remediation-caller
  namespace: orka-system
rules:
  - apiGroups: ["core.orka.ai"]
    resources: ["remediations"]
    verbs: ["create", "get"]
  - apiGroups: ["core.orka.ai"]
    resources: ["remediations/cancel"]
    verbs: ["update"]
  - apiGroups: ["core.orka.ai"]
    resources: ["remediations/patch"]
    verbs: ["get"]
  - apiGroups: ["core.orka.ai"]
    resources: ["tasks"]
    verbs: ["get"]
```

The `tasks/get` permission is used for normal agent Task results. It does not
grant permission to create arbitrary Tasks or publish source changes.

## Submit a report

Keep input files outside source checkouts and use a namespace whose access
policy is appropriate for the report. Normalization minimizes input; it is not
permission to disclose confidential content to the configured model provider.

```json
{
  "title": "Reject an invalid quantity",
  "problem": "The quantity endpoint accepts a negative quantity; it should reject it while accepting positive quantities.",
  "repository": "https://github.com/example/project",
  "ref": "v1.2.3",
  "restricted": false
}
```

Supply a specific affected revision. Orka records the exact resolved commit;
it does not substitute a newer version when the supplied version is unavailable.

```bash
orka --server "$ORKA_URL" --namespace "$ORKA_NAMESPACE" \
  remediate start --input /private/report.json --wait

orka --server "$ORKA_URL" --namespace "$ORKA_NAMESPACE" \
  remediate start --input /private/report.json --validate-only --wait

orka --server "$ORKA_URL" --namespace "$ORKA_NAMESPACE" \
  remediate start --input /private/report.json --patch /private/fix.patch --wait
```

The CLI reports the request identity before submitting. Retain it if the
connection is lost. Retry only the identical request with the same request ID;
a new ID is a new run, not a recovery mechanism.

With `--wait`, progress goes to stderr and the final parent Task result uses
Orka's ordinary agent-result output on stdout, including feedback for failed
verification. Status includes the parent Task name and UID, so the usual Task
commands remain available with their ordinary permissions. There is no separate
remediation feedback format or endpoint.

Use `--validate-only` (`--mode validate`) to assess the report without
generating a fix, `--patch <diff-file>` (`--mode verify`) to verify a
caller-supplied unified diff across `Original` and `Patched`, and optional
`--checks <checks.json>` to run a supplied frozen check bundle deterministically.

The optional `--required-evidence-scope` accepts `source-harness` or
`application-runtime`. Omitting it uses `source-harness`.
Requesting `application-runtime` fails closed with HTTP **422** rather than
running a weaker substitute:

```bash
orka remediate start --input /private/report.json --mode validate \
  --required-evidence-scope application-runtime
```

API callers set the optional top-level `requiredEvidenceScope` field on
`POST /api/v1/remediations`, alongside `requestID`, `mode`, `report`,
`repository`, and `ref`. It is not a field inside the supplied report:

```json
{
  "requestID": "synthetic-runtime-check",
  "mode": "validate",
  "requiredEvidenceScope": "application-runtime",
  "repository": "https://github.com/example/project",
  "ref": "v1.2.3",
  "report": {
    "title": "Synthetic application behavior",
    "problem": "Validate the reported behavior in the running application."
  }
}
```

Unknown, empty, null, or malformed explicit scopes are invalid requests (HTTP
400). Reusing an accepted request ID with a different requirement, including
switching between omitted and explicit `source-harness`, is a conflict (HTTP
409); retries must preserve the identical request.

```bash
orka remediate status RUN_ID
orka remediate cancel RUN_ID
orka remediate download RUN_ID --output /private/new-candidate.patch
```

Use the same server, namespace, and authenticated identity for subsequent
operations. Downloads must target a new private file; existing files are not
overwritten. A downloadable patch remains a candidate unless the run's outcome
explicitly says it was verified for the executed checks.

Credential files require owner-only permissions on Unix. On Windows, ownership
and file ACLs must restrict access to the current user, SYSTEM, and Administrators;
Unix mode bits do not establish Windows privacy. Patch downloads must inherit a
similarly private ACL from their output directory. Unsafe ACLs are rejected before
credentials are read or patch bytes are written.

## What is recorded

Orka automatically binds each run to the original revision, checks, candidate
patch, evidence scope, and accepted task/execution identities. These records support comparison
and recovery; there is no user-facing plan-hash or freezing step.

The candidate cannot change its verification criteria. Changing the checks
requires comparing both original and candidate under the changed checks.
Successful verification is limited to those checks and their configured
environment; it is not a claim that the project is free of defects.

Agent assessments receive readable command stdout or HTTP output only when its
exit code, byte length, and digest exactly match a frozen expectation.
Unmatched or incomplete observations remain unavailable, not inferred from
result labels.

Reports, patches, and execution results are runtime data governed by namespace
authorization and retention. They are not examples to commit to a public
repository. Keep actual incidents, deployment identities, credentials, and run
results out of source control.

Preparation failures emit a bounded stage/category diagnostic in worker stderr
and the Pod termination message, without raw errors or input contents. Collect
these before workload cleanup; a numeric Git exit status alone does not identify
the underlying network or filesystem failure.

## Development checks

The regular Go test suite covers coordination, authorization, input integrity,
and recovery. `make test-remediation-worker` additionally runs the actual native
Git launcher, supervisor, and sandbox guard in offline, resource-bounded
containers with their production capability sets. The launcher test checks hard
limits across repeated execs; the guard test uses a synthetic HTTP server. Pull the pinned
`VALIDATION_TEST_TOOL_IMAGE` first. The `Tests` workflow runs this check in its
`Remediation worker isolation` job, so it cannot silently remain an opt-in skip.
