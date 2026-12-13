# ADR 0038: Validate repository monitor repairs before publishing them

Date: 2026-10-22

## Status

Accepted. Implemented. Builds on the clean-room publication path and the
repository monitor validation image; it changes neither for Tasks outside
repository monitor repairs.

Implementation notes: a failed pre-push validation continues the repair
session with a new repair Task named `<first repair task>-rv<n>` that carries
the failure evidence. Pre-push failures and post-push review-validation
failures share `spec.repair.maxValidationRetries`. When the retries run out
the repair job fails with `repair_validation_failed`; a validation that cannot
run fails the job immediately with `repair_validation_unavailable` and is not
retried, since another agent turn cannot fix it. The implementation details
are recorded under [Implementation](#implementation).

RepositoryScan pre-push patch verification (#1550) uses the same confined
delta path for a different trigger: it validates a security patch against a
RepositoryScan's `patchVerification` command. Both apply the delta through the
`apply-workspace-delta` init container; this ADR covers only repository
monitor repairs and `spec.validation.repairCommand`.

## Context

A repository monitor repair is an agent Task with write workspace intent. When
its turn ends, the runtime supervisor captures the workspace delta as an
`application/vnd.orka.workspace-delta.v1+tar` artifact, and the controller asks
the Workspace Publisher to commit that artifact onto the exact pull request
head and push it, compare-and-swap, to the head branch. Nothing checks that the
change builds or passes tests first.

`spec.validation.image` only checks reviews: the reviewer picks one command, and
Orka runs it in a separate container against the exact head, read-only, with a
deny-all NetworkPolicy. A broken repair is therefore pushed first and caught,
at best, by the next review.

A live run on orka-agents/agentkit#75 showed the cost. The repairer had no Go
toolchain, so its first fix pushed a test that asserted the wrong line. Nothing
noticed until the following review, and the loop spent one of its three repairs
on undoing that. GitHub also held CI for the commits Orka pushed to the fork
until a maintainer approved them, so CI could not catch it either. Every tool we
surveyed that validates its own fixes (Copilot, Codex, Aider, OpenHands) runs
the checks before pushing, and OpenHands has the same split as Orka: the agent
edits in a sandbox and a fresh clone publishes the extracted diff.

Repairers can now mount a language toolbox and are told to run the checks, but
that is the agent reporting on its own work. The gate has to be something the
agent cannot fake.

## Decision

### Run the validation image on the head plus the repair's patch

When a monitor with `spec.validation.image` repairs a pull request, the
controller does not create the Publication when the repair Task's turn ends.
It first creates a repair validation Task:

1. **Image:** the monitor's validation image, pinned by digest as today.
2. **Checkout:** the exact pull request head the repair started from (the
   repair's `expectedRemoteSHA`), through the existing checkout init container
   and read credential.
3. **Patch:** an Orka-owned init container downloads the repair's delta
   artifact and applies it to the checkout. It uses a single-use artifact
   capability bound to that artifact's digest, the validation Task's UID, and a
   short expiry, with download as the only operation. It applies the delta with
   the shared workspace delta rules: no paths outside the relative root and no
   symlinks that escape it, directly or through a chain of links. A mismatched
   digest fails the Task before any user code runs.
4. **Network:** the existing deny-all NetworkPolicy gate, after the patch is in
   place and before the command starts.
5. **Command:** the operator's `spec.validation.repairCommand`, for example
   `make test`. The repairer does not choose it: it is the party being checked.
   Without a repair command, repairs are not gated, as today.

The command's output stays suppressed as it is for review validation. Only the
exit status and the existing bounded, redacted evidence are recorded.

### Publish only what passed

The controller records the validation result against the delta artifact's
digest. It creates the Publication only when a passing result exists for the
exact digest it is about to publish. If the repair session continues and
produces a different delta, that delta is validated again.

### Feed failures back, bounded by the existing retry limit

A failing validation does not push. The controller continues the repair session
with the failure evidence, up to `spec.repair.maxValidationRetries` times (the
field exists today and defaults to 2). It stays one budget per repair job:
today it counts review-validation failures after a repair is pushed, and
pre-push validation failures count against the same limit rather than a new
field. With the gate in place, failures after the push should become rare, so
the two uses converge on "how often may this repair fail validation". When the
retries run out, the repair job
fails with `repair_validation_failed`, nothing is pushed, and the pull request's
readiness status says why. A validation Task that cannot run, such as an image
pull failure, fails closed the same way, recorded as `unavailable`.

## Alternatives considered

- **A brokered check tool in the repair session.** The runtime supervisor would
  run the checks in the repair workspace and record the exit status against the
  delta. It is closer to Copilot and Aider, but it changes the harness protocol
  and process isolation, and the checks would run in an environment the agent
  controls.
- **Push to a staging ref, validate from Git, then fast-forward the branch.**
  It reuses Git as the transport, but it writes unvalidated code to the
  contributor's fork or the base repository first, can start CI there, and
  depends on custom ref namespaces GitHub may not accept.
- **Run validation inside the Workspace Publisher.** The publisher is a clean
  room that never executes repository code; giving it arbitrary execution
  removes the property that makes it trustworthy.
- **Trust the repairer's toolbox and instructions.** Kept as a complement,
  since it catches most failures before the gate runs, but it is not a gate.

## Consequences

- Each repair costs one more container run before it is pushed, and a failing
  repair costs up to `maxValidationRetries` more agent turns.
- Operators must set `spec.validation.repairCommand` for the gate to apply, and
  the validation image must contain everything that command needs, offline.
- A new artifact capability role lets a validation Pod download one delta. It
  is scoped to one digest and one Task and never permits upload.
- Repairs whose tests pass but are still wrong are left to the next review, as
  today; the gate catches build and test failures, not bad judgment.

## Implementation

### Which Tasks are gated

The dispatcher recognizes a repair only from facts a Task editor cannot
change: an agent Task with write intent, an exact `expectedRemoteSHA`, and a
RepositoryMonitor controller reference, which admission holds. Labels and
annotations are mutable metadata, so removing them never disables the gate.
Orphan deletion of a RepositoryMonitor drops the owner reference but keeps the
admission-held monitor markers; such a repair can no longer be checked against
its monitor, so it fails closed. A monitor that cannot be read, or was replaced
by one with a different UID, also fails closed.

### The validation Task and its patch

The validation Task is owned by the exact repair Task incarnation, so replacing
or deleting the repair garbage-collects it. Its name is derived from the repair
name, the repair UID, and the patch digest, so a different patch always gets a
different validation Task. Before creating it, the controller persists an
append-only binding of the validation Task to its repair, monitor, image, head,
command, and patch digest; the Task reconciler refuses to run a repair
validation Task whose binding, command Secret, or rendered spec no longer
match.

The patch is applied by the same `apply-workspace-delta` init container that
RepositoryScan pre-push verification uses, driven by the shared
`orka.ai/validation-delta-*` annotations and a capability Secret. The
capability is bound to the validation Task's UID, which exists only after the
Task is created, so the controller creates the Task, then issues the
capability, writes the Secret, and stamps the delta annotations, including the
request digest computed for that UID. The Task reconciler does not build the
validation Job until those annotations are present and match the request it
recomputes from the Task; partial or mismatched annotations, or no binding
within the capability lifetime (five minutes), fail the validation Task as a
confinement error. The confinement check that guards the network gate
requires the delta init container on a repair validation Pod and rejects it on
a review validation Pod.

A capability lives at most five minutes. Until the delta init container has
terminated, the controller re-issues it every minute and rewrites the Secret,
so with default kubelet settings (a one-minute sync period) Secret propagation
delivers an unexpired token even when an earlier init container is slow. A
controller outage longer than the capability lifetime can still let the token
expire; the download then fails and the repair fails closed as unavailable.
Every re-issue binds the same request, so the artifact ledger still admits a
single download. The validation Task's download identity is retired when the
Task is deleted and again when the repair is finalized, so a deleted
validation Task does not keep the patch live. Both paths decide from durable
provenance, not from mutable labels or annotations: the repair retires every
Task it controls, and a deleted validation Task also qualifies through its
recorded repair binding.

Repository control paths are checked when the runtime supervisor captures the
repair's delta and again by the publisher, so the validation applier does not
repeat that check.

### The verdict

Only a command that ran and failed, or that started and ran past the validation
timeout, is a failure; any other unsuccessful end is `unavailable`. Environment
failures as review validation defines them, an exit code listed in
`spec.validation.unavailableExitCodes` or an OOMKilled validation container,
are also `unavailable`, so they neither consume a retry nor reach the repairer
as a failing patch. The verdict is appended against the exact patch digest and
read back, and publication follows only a durable pass for that digest. A
conflicting earlier result fails closed. A pass counts only while the live
monitor still requires the image and command digest it was produced with, so a
check the operator changed or removed mid-validation fails closed. The evidence
copied into `status.delivery.message` is cut to 960 characters to stay inside
that field's 1024-character schema bound. A gate interrupted by Task
cancellation records nothing and settles the delivery as cancelled before
publish, also when the cancellation arrives as the validation Task finishes,
so a cancelled repair is never retried. If the repair's cancellation state
cannot be read at that point, the verdict is recorded as `unavailable`.

### Waiting for the verdict

The gate runs inside the repair's turn, so the repair's runtime session and
its dispatcher slot stay held until the verdict. The wait is bounded by the
validation timeout (45 minutes, which also bounds the command) plus a fixed
15 minutes for scheduling, image pulls, the checkout, the delta binding, and
the network gate; when it expires the repair fails closed as unavailable. The
slack is not configurable per monitor: it covers only those pre-command
phases, which an operator does not control per monitor, and the command
itself is bounded by the validation timeout. Every API or storage call during
the wait runs under the wait deadline, so a stalled API server cannot hold the
session past it, and the verdict is recorded under its own 30-second bound
after the deadline.

### Retries

A repair's validation attempt count and its first Task's name are annotations
that admission holds, so editing a Task cannot reset the retry budget. Each
retry is named from the first Task and continues the same session with a
prompt that repeats the whole command, because the command's output is hidden
and the command is all the repairer has to work out what failed. A retry keeps
the labels and annotations the monitor set at creation and drops the runtime
metadata the failed attempt picked up. A repair whose cancellation was
requested, or that is being deleted, is not retried. The repair job's push
record names the exact Task UID allowed to publish for the job, so the
controller moves that binding from the failed attempt to the retry before it
switches the job to the retry. If it stops between the two steps, the next
ingestion looks up the Task the binding names, checks that it is the next
retry in the same lineage, and finishes the switch, even when the failed
attempt has since been deleted; it does not re-render the retry or re-check
the budget, which were settled when the retry was created. When the
controller stops after creating the retry but before moving the binding, the
next ingestion adopts the existing retry before it applies the current
budget, if its owner, its spec apart from the rendered prompt, and the labels
and annotations the monitor set all match; metadata added later, such as the
ACP queue timestamp, does not block adoption. A retry that does not match is
never adopted: the controller settles the job on the failed attempt, so one
bad Task cannot stall ingestion for the rest of the monitor, and it requests
cancellation of the mismatched Task only when the monitor controls it. A Task
the monitor does not own that happens to hold the retry name is left alone.
Both lookups read the API server directly rather than the
informer cache, so a retry the cache has not seen yet is not mistaken for a
lost Task.
