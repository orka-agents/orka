# 77. Run a monitor-owned baseline validation on every reviewed head

Date: 2026-12-04

## Status

Proposed. Reverses part of #459 for pull request reviews: it adds a monitor-owned command,
`spec.validation.baseline`, alongside the reviewer-chosen validation. The deprecated
`spec.validation.mode` and `spec.validation.commands` stay rejected. Builds on
[ADR 0038](0038-repository-monitor-repair-validation.md), which already runs an
operator-owned command before a repair is pushed.

## Context

Since #459, a RepositoryMonitor with `spec.validation.image` validates a review like this:

- **The reviewer picks a command:** it calls `run_validation` (`internal/tools/run_validation.go`)
  with one shell command it chose after reading the checkout.
- **Orka binds it:** the controller binds the command's digest to the review Task, the image
  and the head SHA with a `validation_command_bound` monitor event, and stores the command in
  an immutable Secret.
- **Orka runs it confined:** the command runs in a child container Task with a read-only
  workspace, a deny-all NetworkPolicy, a network probe, a separate UID, and a 45-minute timeout
  (`tools.RepositoryValidationTimeout`).
- **The outcome gates readiness:** `repositoryMonitorReviewValidation`
  (`internal/controller/repositorymonitor_review_ingest.go`) turns the Task's outcome into
  `passed`, `failed`, `unavailable` or `not_run`. A `passed` verdict with anything other than
  `passed` validation is downgraded. Readiness (`repositoryMonitorReadyOutcome` in
  `repositorymonitor_readiness.go`) requires the review record's `ValidationStatus` to be
  `passed` for the configured image.

#459 removed `validation.commands` and `validation.mode` for two good reasons:

- **The commands never ran.** They were only copied into the reviewer's prompt (#458), so a
  review could pass with validation that never happened. #459 made execution real and
  controller-enforced.
- **A fixed list couldn't follow the change.** The same monitor serves documentation-only
  changes and changes to packages whose tests need minutes and gigabytes. #459 let the
  reviewer choose the scope from the change instead.

The legacy fields stay in the CRD only so the controller can report
`LegacyValidationCommandsUnsupported` rather than silently run without validation.

What #459 enforces is that the command the reviewer picked ran and exited 0. Nothing sets a
minimum for that command:

- **The reviewer chooses its own check.** The reviewer is the party whose judgement is being
  checked, and it reads untrusted repository content. A careless or prompt-injected reviewer
  can pick `true`, or check one unchanged package, and readiness still reports success.
- **The standard varies.** What runs depends on the prompt and differs from review to review,
  so two heads of the same pull request can be held to different standards. The review record
  keeps only the command digest, so it can't say what standard a head met.
- **A narrow check can't be widened.** `run_validation` allows one command per review and
  refuses a second.

ADR 0038 already made this choice for repairs. Its pre-push check runs the operator's
`spec.validation.repairCommand` because the repairer is the party being checked. Reviews need
the same property and must keep scope that follows the change.

## Options

### A. A controller-run, monitor-owned baseline

The monitor names one baseline command. For every reviewed head, the controller runs it itself
as a second validation Task and passes in the base SHA and the changed files. The recipe picks
its scope from the changed files. Readiness requires the baseline to pass, and the reviewer's
`run_validation` stays as optional extra evidence.

- **For:**
  - The reviewer can't choose, skip or narrow what gates readiness.
  - The record says exactly which recipe a head passed.
  - Scope still follows the change, from a deterministic path map rather than a model's
    judgement.
  - It reuses the existing validation confinement unchanged, and it matches ADR 0038.
- **Against:**
  - Every reviewed head needs one more container run.
  - A whole-tree recipe needs more CPU, memory and time than the defaults.
  - The operator owns the recipe's correctness: an empty path map passes everything.

### B. A floor on the reviewer's command

The monitor names a minimum. `run_validation` either rejects commands that don't contain it,
or runs `floor && <reviewer command>` as the one validation Task.

- **For:** no second Task.
- **Against:**
  - Checking a shell string for a required command isn't enforceable. `make test || true`, an
    aliased `make` or a `-run` filter all contain the floor and defeat it.
  - Composing the two still depends on the reviewer calling the tool at all. A reviewer that
    doesn't call it produces `not_run` and no evidence.
  - It folds two outcomes into one exit status, so a failure can't be attributed.
  - It spends the review's single `run_validation` call.
  - Once the controller composes the floor, this is option A with worse attribution.

### C. A recipe declared only by the image

The controller runs a fixed path inside the validation image, such as `/orka/validate`, and the
monitor names nothing beyond the image.

- **For:** the image digest alone pins the recipe.
- **Against:**
  - Orka would impose a path convention on every validation image.
  - One image couldn't serve two monitors with different recipes.
  - The monitor would no longer show what runs.

Option A covers this case: point the baseline command at a script shipped in the image and you
get the same pinning.

### D. Rely on repository CI and expected checks

Readiness already requires every reported check to be green.

- **For:** no new execution in Orka.
- **Against:** a pull request's CI comes from the pull request's own workflow files, so the
  change under review can change what its checks run. CI complements a controller-run baseline
  but can't replace one.

### E. Keep reviewer-selected validation and strengthen the prompt

- **Against:** a prompt isn't a control, and #458 showed what happens when validation is prose.

## Decision

Adopt option A.

### API

Add an optional `spec.validation.baseline` to RepositoryMonitor:

```yaml
spec:
  validation:
    image: registry.example/validate@sha256:...
    baseline:
      command: /usr/local/bin/validate-ci
      recipeVersion: "2026-12-04.1"
```

- **`command`:** required when `baseline` is set. It's one shell command, run the same way as
  `run_validation`'s command: `/bin/sh -c` in the validation checkout, offline. It has the same
  limits as reviewer commands: valid UTF-8, no NUL bytes, at most
  `workerenv.RepositoryValidationMaxCommandBytes` (8192) bytes, and refused when
  `redact.SensitiveText` would change it.
- **`recipeVersion`:** an optional operator label of at most 63 characters matching
  `^[A-Za-z0-9][A-Za-z0-9._-]*$`. Orka records and displays it without interpreting it.
- **Validation:** a CEL rule requires `image` when `baseline` is set, and
  `internal/api/monitor_handlers.go` enforces the same.

`mode` and `commands` stay rejected. Reusing `commands` would make monitors refused since #459
start running stale command lists with a different meaning.

### Execution

When the controller creates a review Task and the monitor has a baseline, it creates the
baseline validation Task in the same step.

- **Same confinement:** it's a container Task controlled by the review Task, with a name that
  keeps the `-validation` suffix, so `mayBeRepositoryMonitorValidationTask` classifies it. It
  goes through the same path as reviewer validation: the durable command binding, the
  immutable command Secret, the read-only workspace at the exact head, the deny-all
  NetworkPolicy and probe, the separate UID, the process limit, and the wrapper that discards
  output.
- **Its own binding:** the binding records the source (`baseline` or `reviewer`) and an input
  digest. A reviewer-created Task can never stand in for the baseline, and the baseline can
  never stand in for the reviewer's.
- **Inputs to the command:**
  - `ORKA_VALIDATION_BASE_SHA` and `ORKA_VALIDATION_HEAD_SHA`.
  - `ORKA_VALIDATION_CHANGED_FILES`: the path to a read-only file of repository-relative paths.
    The paths are NUL-separated, sorted and unique. A renamed file contributes both its old and
    new paths, and deleted files are included.
  - `ORKA_VALIDATION_CHANGED_FILES_COMPLETE`: `true` or `false`. It's `false` when the forge
    returned fewer files than the pull request reports, or when its listing limit was reached
    (3,000 files for GitHub's pull request files endpoint).
  - `ORKA_VALIDATION_RECIPE_VERSION`.
- **File names, not a base tree:** the workspace is a shallow checkout of the head. The
  changed-file list travels in the immutable command Secret under a second key, and the
  materialize init container checks its digest against the binding, as it does for the
  command.
- **Exit status and classification:** the baseline uses the same classification as reviewer
  validation, including image-declared environment exits.
  - Exit 0 is `passed`, and any other executed exit is `failed`.
  - An exit listed in `spec.validation.unavailableExitCodes` is `environment_failed`, and so is
    an OOMKilled container, whatever the list says.
  - An environment that couldn't run the command at all is `unavailable`.
- **Fail-safe recipes:** when `ORKA_VALIDATION_CHANGED_FILES_COMPLETE` is `false`, or a path
  matches no rule, a recipe must run its full set. That's the contract between the operator
  and their image. Orka documents it but doesn't enforce it.

### Review outcome

Review ingestion waits until both the review Task and the baseline Task are terminal. Then:

| Baseline status | Effect on a `passed` verdict |
| --- | --- |
| `failed` | Becomes `needs_changes`, repairable, and the repair gets the baseline's bounded, redacted evidence |
| `environment_failed` | Becomes `needs_human`, not repairable. The head stays fresh until the validation image or baseline changes, so it isn't re-reviewed in a loop |
| `unavailable` or `not_run` | Becomes `needs_human`. The head isn't marked fresh, so it's reviewed again |

When a baseline is configured, the reviewer's own validation is extra evidence:

- `failed` still downgrades the verdict to `needs_changes`.
- `not_run`, `unavailable` and `environment_failed` leave the verdict as it stands.

The review record (`ReviewRecord` in `pkg/storage/v1/monitor_types.go`) gains these fields:

| Field | Holds |
| --- | --- |
| `BaselineTask` | The baseline Task's name |
| `BaselineCommandDigest` | The command's digest, from the same function as `ValidationCommandDigest` |
| `BaselineInputDigest` | A digest of the base SHA, head SHA, completeness flag and changed-file list |
| `BaselineRecipeVersion` | The recipe version |
| `BaselineStatus` | The baseline's validation status |
| `BaselineEvidence` | Evidence bounded and redacted by `boundRepositoryMonitorValidationEvidence` |

`ValidationImage` already holds the image digest. Because these fields change the storage
contract, `ContractRevision` goes up and the shared storage tests gain a round-trip case.

### Readiness

- **Records must match the current baseline:** `repositoryMonitorReviewRecordMatchesValidationPolicy`
  also requires the record's baseline command digest and recipe version to match the monitor's
  current baseline.
- **The baseline must pass:** when the monitor has a baseline,
  `repositoryMonitorReviewRecordAllowsAutomerge` requires `BaselineStatus` to be `passed`.
- **Changing the baseline resets readiness:** once the operator changes the baseline, earlier
  passes stop counting and heads are reviewed again, as when the image changes today.

### Repairs

ADR 0038's `repairCommand` is unchanged. Once that ADR is implemented, a later change may
default `repairCommand` to the baseline command. For a repair, the changed files would be the
pull request's plus the patch's.

### Deferred: dependency changes

The validation image is offline and carries a module cache built from the base branch. A pull
request that changes `go.mod` or `go.sum` needs modules the image doesn't have, so its baseline
can't pass offline. A recipe that detects this exits with one of the image's declared
environment exit codes, and the pull request ends at `needs_human` as `environment_failed`.

Deferred to a later change: a controller-run prefetch step that only downloads modules, with
checksum verification on and no pull request code executed. Until it exists, such pull
requests stay with human review.

## Consequences

- **More work per head:** every reviewed head needs one more container run, and the baseline
  is usually the longest check.
- **Operators own the recipe and the image:** a stale image shows up as `environment_failed`,
  and an incomplete path map shows up as a weak gate.
- **A deterministic gate:** readiness no longer depends on which command a model chose to run.
  The record says which image, recipe and inputs a head passed.
- **Storage adapters:** the storage contract gains six optional `ReviewRecord` fields.
  Out-of-tree adapters must store them before a monitor with a baseline can report ready
  against them.
- **No change without a baseline:** monitors without `baseline` keep reviewer-chosen
  validation exactly as before.
