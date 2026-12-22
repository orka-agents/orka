---
slug: /repository-monitors
description: "Watching a repository and having agents triage, review, and repair on a schedule."
---

# Repository monitors

A `RepositoryMonitor` puts a GitHub repository under agent care. It reviews pull requests as
they arrive and posts the findings back, and it can also plan and implement issues, repair
pull requests when review or CI asks, and publish a readiness check that GitHub's auto-merge
can wait on. Every run, item, review, and GitHub write is recorded durably and shown in the
API, the CLI, and the dashboard's **Monitors** page.

Reviews run as read-only coding-agent Tasks bound to the exact pull request head. GitHub
writes — review comments, branch pushes, pull requests, labels, and statuses — are made by
Orka's controller and publisher and recorded in an audit log, never by an agent. GitHub's own auto-merge owns merging; Orka publishes
readiness and never merges.

:::tip[Runnable examples]
[`repository-monitor-pr-review-repair`](https://github.com/orka-agents/orka/tree/main/examples/repository-monitor-pr-review-repair)
reviews and repairs pull requests;
[`repository-monitor-issue-plan-only`](https://github.com/orka-agents/orka/tree/main/examples/repository-monitor-issue-plan-only)
triages and plans issues without writing code. To go from an issue label to a merge-ready
pull request, see [Issue-to-PR automation](issue-to-pr-automation.md).
:::

## What it does

A repository monitor can:

- list open pull requests for one GitHub repository and base branch
- inventory open GitHub issues, excluding pull-request-shaped issues
- skip drafts unless explicitly configured to include them
- skip PRs blocked by configured protected or pause labels
- skip PR heads that already have a fresh review result
- queue one read-only review task per selected PR head
- refetch one pull request for targeted manual and webhook runs before queueing review work
- queue exact-head monitor runs from GitHub pull request webhook events
- ingest typed JSON review results from completed review tasks
- store monitor runs, issue/PR items, command events, workflow actions, action records, implementation jobs, mutation records, review records, and audit events durably
- show monitor status, recent runs, workflow timeline, blocked reasons, implementation jobs, mutation audit, issues, and the PR queue in the dashboard under **Monitors**

The review Task is bound to the exact PR head SHA. It runs as a `type: agent` Task with `workspace.intent: read`, receives no Git credential, and must leave the verified tree unchanged. If `spec.review.publish.enabled` is true, the controller later revalidates the PR state and may publish a deterministic neutral `COMMENT` review with `spec.forgeCredentialRef`.

## Prerequisites

Create a built-in runtime Agent in the same namespace as the monitor, or set `spec.agents.reviewer.namespace` explicitly. Built-in runtime Agents must not set `spec.secretRef`; provider authentication is supplied by the controller-managed runtime proxy.

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Agent
metadata:
  name: repo-reviewer
  namespace: orka-system
spec:
  runtime:
    type: claude
    defaultMaxTurns: 50
    defaultAllowedTools:
      - Read
      - Grep
      - Glob
  model:
    name: claude-opus-5
  systemPrompt:
    inline: |
      Review the exact pull request head for correctness, tests, security, and maintainability.
      Return concise, structured findings and do not mutate GitHub.
```

For private repositories or higher GitHub rate limits, create a source-read Secret in the monitor namespace. When a monitor is created or updated through the API, Orka validates that each configured credential Secret exists and contains a non-empty `token`, `password`, or `GITHUB_TOKEN` key.

```bash
kubectl create secret generic repo-monitor-source-read \
  --namespace orka-system \
  --from-literal=token='<read-only-github-token>'
```

For review, triage, research, and planning Tasks, the controller maps `RepositoryMonitor.spec.readCredentialRef` to top-level `workspace.readCredentialRef`. `spec.gitSecretRef` is accepted only as a compatibility fallback for this source-read role. The clean-room source boundary resolves it for same-repository private PR heads; the ACP runtime never receives the Secret. Fork PR heads use the eligible source repository URL and remain read-only.

Implementation and repair are write workflows and require four explicit, pairwise-distinct Secret references:

| RepositoryMonitor field | Task workspace role | Required capability |
| --- | --- | --- |
| `readCredentialRef` | `workspace.readCredentialRef` | Source clone/read only |
| `publicationReadCredentialRef` | `workspace.publicationReadCredentialRef` | Target preflight and independent verification only |
| `publicationCredentialRef` | `workspace.publicationCredentialRef` | Exact compare-and-swap branch push |
| `forgeCredentialRef` | `workspace.forgeCredentialRef` | Controller-owned GitHub API operations and PR reconciliation |

`gitSecretRef` never supplies a write, publication, or forge role. A write Task is not created when any explicit role is missing or when two roles reference the same Secret. Credential values are resolved only by the controller/Workspace Publisher brokers and never appear in ACP process environment, prompts, Task status, or delivery receipts.

## Create a monitor

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: RepositoryMonitor
metadata:
  name: example-app
  namespace: orka-system
spec:
  provider: github
  repoURL: https://github.com/example/app
  branch: main
  readCredentialRef:
    name: repo-monitor-source-read
  schedule: "*/30 * * * *"
  timeZone: "UTC"
  targets:
    pullRequests:
      enabled: true
      includeDrafts: false
      maxPerRun: 10
  agents:
    reviewer:
      name: repo-reviewer
  review:
    event: COMMENT
    staleReviewTTL: 24h
    exactEventEnabled: true
  policy:
    protectedLabels:
      - security-sensitive
    pauseLabels:
      - orka:pause
  validation:
    image: ghcr.io/example/app-validation@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
```

Apply it with:

```bash
kubectl apply -f repository-monitor.yaml
```

The controller normalizes `provider`, `owner`, `repository`, `branch`, pull request enablement, `maxPerRun`, and `review.event` when omitted. `review.publish.enabled` defaults to `false`; when enabled, V1 rejects publish events other than `COMMENT` and same-head policies other than `skip` or `update`.

### When a new commit arrives

The monitor confirms the live pull request head before requesting cancellation of an obsolete automatic review and its validation Task. A review explicitly requested by command or through an authorized `spec.review.requesters` label event retains its request provenance across retries. Using `includeLabels` alone selects which pull requests the monitor watches. Reviews in that scope remain automatic and can be superseded.

### Limit the monitor to labelled pull requests

By default a monitor covers every open pull request on its branch. To opt pull requests in one at a time, set `spec.targets.pullRequests.includeLabels`:

```yaml
spec:
  targets:
    pullRequests:
      includeLabels:
        - orka:review
```

Only pull requests with at least one of these labels (case-insensitive) are reviewed, repaired, or given a readiness status. Orka reads the labels on every inventory run, so no webhook is needed. Removing the label retires the pull request from the monitor: its unfinished review and repair Tasks are cancelled, a readiness status it already published turns to failure, and a stop it was under still applies if the label returns. Commands that target an unlabelled pull request are blocked with `target_not_included`, except `stop`, which always applies. Readiness is a commit status, so an unlabelled pull request whose head commit and base branch match a labelled one shows that pull request's readiness. This setting cannot be combined with issue implementation, because the pull requests Orka opens would not carry the label.

### Limit the monitor to pull requests by author

To follow only your own pull requests, for example in a repository where you cannot add labels, set `spec.targets.pullRequests.authors`:

```yaml
spec:
  targets:
    pullRequests:
      authors:
        - octocat
        - dependabot[bot]
```

Each entry is a GitHub login, with an optional `[bot]` suffix for an app account, and at most 16 are allowed. Logins are compared with the pull request author case-insensitively. Pull requests from forks are matched by the author of the pull request, not by the account that owns the head repository.

When `authors` is set, a pull request is in the monitor's scope only if its author matches and any `includeLabels` rule also admits it. `maxPerRun` counts only pull requests that pass the author filter. Orka reads the author on every inventory run. A pull request whose author does not match is retired exactly as a pull request that lost its include label is: its unfinished Tasks are cancelled, a readiness status it already published turns to failure, and a stop it was under still applies. The retired item carries the `not_included` skip reason. Commands that target such a pull request are blocked with `target_author_not_included`, except `stop`, which always applies, and exact pull request or review comment events for it do not queue a run. Unset, behavior is unchanged. This setting cannot be combined with issue implementation, because the pull requests Orka opens are authored by the implementer.

Orka cannot install a webhook on a repository you do not administer, so rely on scheduled polling there and leave `spec.review.exactEventEnabled` off. On a repository that someone else owns, also keep `spec.review.publish.enabled` off so Orka does not post reviews or readiness statuses on it. Reviews are then recorded in the monitor's state and results, not on the pull request.

### Repair labelled pull requests

With `spec.repair.enabled`, Orka repairs every pull request it reviews. Repair labels narrow that, so one label asks for a review and another for fixes:

```yaml
spec:
  targets:
    pullRequests:
      includeLabels:
        - orka:review
  repair:
    enabled: true
    maxRepairsPerPR: 3
    includeLabels:
      - orka:fix
    ciOnlyLabels:
      - orka:fix-ci
```

| Label | Review | Fixes |
| --- | --- | --- |
| `orka:review` | Yes | None |
| `orka:fix` | Yes | Review findings, CI the pull request broke, and behind branches (via GitHub update-branch; merge conflicts fail readiness and require human resolution) |
| `orka:fix-ci` | No | CI the pull request broke |

A pull request with a `repair.includeLabels` label is reviewed even when `targets.pullRequests.includeLabels` does not list that label. Each head is reviewed before it is repaired, so the label runs a review-fix loop: findings from a `needs_changes` review are fixed first, CI is fixed once the review has nothing to fix, and every pushed fix is reviewed again. The loop stops when the review passes and no check the pull request broke is failing, or when the repair limits are reached.

A `repair.ciOnlyLabels` pull request is not reviewed unless the monitor selects it for review anyway, for example because `targets.pullRequests.includeLabels` is empty or a review include label is also present. A pull request selected only for CI repair gets no published review or readiness status, and a `review` command on it is blocked with `ci_only`. The label limits repair to CI even when the monitor would otherwise repair that pull request in full; a `repair.includeLabels` label on the same pull request takes precedence.

Before each new repair that a label grants, and again before a queued repair runs, Orka reads the pull request's event history to find who added the label and checks that account's repository permission against `spec.triggers.github.labels.requireActorPermission` (default `write`) and `spec.policy.allowedRepositoryPermissions`. GitHub lets accounts with the Triage role add labels, so this check stops them from getting code pushed. A label added by an account without the permission, or one Orka cannot resolve, marks the repair `repair_label_actor_not_permitted`. Its event carries the strongest labeller's `permission` (`none` for an account with no repository access) and names the clause that refused it, or no clause when no labeller could be resolved. A queued repair whose label was removed before it ran is skipped as `repair_scope_withdrawn`, and a queued CI repair whose head no longer has a failure the pull request introduced is skipped as `no_introduced_ci_failure`. Repair commands sent through the API are not label-gated.

Repair labels cannot be combined with issue implementation.

### Limit who can request reviews

A label gate lets anyone who can add labels start a review, and GitHub gives that to the Triage role. To limit review requests to the people who own the code, set `spec.review.requesters`:

```yaml
spec:
  targets:
    pullRequests:
      includeLabels:
        - orka:review
  review:
    trigger: open
    requesters:
      codeOwners: Repository
      teams:
        - my-org/maintainers
```

A labelled pull request is then reviewed only if an admitted account added one of its review labels (`targets.pullRequests.includeLabels` or `repair.includeLabels`). Orka checks the account that last added each review label still on the pull request, one admitted label is enough, and Orka checks that when selecting work. With `codeOwners: Repository`, an account is admitted if the CODEOWNERS file on the pull request's base branch names it on any rule, or names a visible team with write access to the repository where it has an active membership, and the account itself has write access to the repository, as GitHub requires of code owners. Each entry in `teams` admits that team's active members, whatever their repository role. Orka reads who added the label from the pull request's event history, so the check gives the same answer for scheduled and webhook runs. A repair label that causes reviews needs both this check and the permission check above. A refused review requester blocks full automatic repair, but a permitted account can still independently request CI-only repair with a `repair.ciOnlyLabels` label.

When an admitted account removes a review label and adds it again after the last review started, Orka reviews the current head once more. That holds even if the head was already reviewed or `trigger: open` would otherwise skip it. A label added before the last review never triggers one, so turning the field on doesn't re-review existing pull requests. Whether the new review is published follows `review.publish.sameHeadPolicy`: with `skip`, a second review of an unchanged head is recorded but not posted. With `update`, Orka rewrites the published summary only when the re-review reaches a different verdict, and inline comments stay as first published, so a re-label that confirms the earlier verdict changes nothing visible.

A pull request whose labeller is not admitted is skipped as `review_requester_not_authorized`. If Orka cannot complete the check, the pull request is skipped as `review_requesters_unavailable` and the monitor's `ReviewRequestersReady` condition is set to false. That happens when GitHub refuses a lookup (`GitHubPermissionMissing`), when there is no CODEOWNERS file on the base branch (`CodeOwnersUnavailable`), when a team is not visible to the credential (`TeamNotVisible`), or when the label history is longer than Orka reads or has no `labeled` event for a review label on the pull request (`EventHistoryIncomplete`). The credential needs Contents read permission for CODEOWNERS and organization Members read permission for team checks. Each skip records one `item_skipped` event when the pull request enters that state. A problem found by any run sets the condition to false. Only a run over every pull request sets it back to true, or to unknown (`NoRequestsChecked`) when no labelled pull request needed a check. If `targets.pullRequests.includeLabels` is empty, the API server rejects `review.requesters`, because every pull request would be reviewed and nothing would be gated. A review that was already queued when its label changed hands still runs. See [ADR 0071](https://github.com/orka-agents/orka/blob/main/docs/adr/0071-repository-monitor-review-requesters.md) for the design.

If an existing monitor still uses `validation.mode` and `validation.commands`, migrate it before upgrading the controller. Apply the new CRD first, replace the legacy fields with a digest-pinned `validation.image`, and remove the old fields. The compatibility schema preserves a non-empty legacy command list long enough for the controller to report `LegacyValidationCommandsUnsupported`; it will not run the monitor with validation silently disabled.

## Run manually

Scheduled runs are queued from `spec.schedule` when the monitor is not suspended. You can also trigger a manual run through the API:

```bash
curl -X POST \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  "https://<orka-api-host>/api/v1/monitors/repositories/example-app/runs?namespace=orka-system" \
  -d '{}'
```

To target one pull request, include `targetKind` and `targetNumber`:

```json
{
  "targetKind": "pull_request",
  "targetNumber": 123
}
```

`targetSHA` can also be supplied to require an exact head SHA match.

When `targetNumber` is set, the controller fetches that pull request directly from GitHub before applying the monitor's open-state, base-branch, draft, label, stale-review, and optional `targetSHA` checks. Targeted runs do not retire missing or out-of-scope items from the repository-wide inventory, so monitor status counts continue to summarize the stored PR queue rather than only the targeted PR.

A run never re-reviews a head whose review is still current. To review the same head again, for example after you change the reviewer's rules, send a `review` command for that head:

```bash
curl -X POST \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  "https://<orka-api-host>/api/v1/monitors/repositories/example-app/commands?namespace=orka-system" \
  -d '{"kind": "pull_request", "number": 123, "intent": "review", "targetSHA": "<head sha>"}'
```

`fix`, `fix_ci`, and `update_branch` commands take the same body. Commands sent through the API are not limited by repair labels.

## Run from GitHub events

Repository monitors can also receive exact pull request events through the same signed GitHub webhook endpoint used by label triggers. Configure the repository webhook for `Pull requests` events and set `spec.review.exactEventEnabled: true` on the monitor.

When `/webhooks/github` receives an `opened`, `reopened`, `synchronize`, `ready_for_review`, `labeled`, or `unlabeled` pull request event, Orka matches monitors by repository and base branch. If the controller has a watch namespace, only monitors in that namespace are considered; otherwise monitors across all namespaces are eligible. A matching monitor queues a run with `targetKind: pull_request`, the PR number, and the exact head SHA from the webhook payload. Replayed deliveries and already-queued runs for the same PR head are accepted without creating duplicate monitor work. If a previous exact-event run for the same delivery failed before the queued audit event was recorded, a webhook retry can requeue that failed run.

Exact event runs are still read-only review runs. They are stored with trigger `pull_request_event`, create an `exact_event_run_queued` audit event, and wait behind any active or queued monitor run. When the run executes, Orka refetches the current pull request by number and skips review work if the PR is no longer open, moved to another base branch, or no longer matches the event head SHA.

## Inspect state

Use `kubectl` for CRD-level status:

```bash
kubectl get repositorymonitors -n orka-system
kubectl describe repositorymonitor example-app -n orka-system
```

Use the API or dashboard for durable run and item state:

```bash
curl -H "Authorization: Bearer $TOKEN" \
  "https://<orka-api-host>/api/v1/monitors/repositories?namespace=orka-system"

curl -H "Authorization: Bearer $TOKEN" \
  "https://<orka-api-host>/api/v1/monitors/repositories/example-app/runs?namespace=orka-system"

curl -H "Authorization: Bearer $TOKEN" \
  "https://<orka-api-host>/api/v1/monitors/repositories/example-app/items?namespace=orka-system&kind=pull_request"

curl -H "Authorization: Bearer $TOKEN" \
  "https://<orka-api-host>/api/v1/monitors/events?namespace=orka-system&name=example-app"
```

The embedded dashboard shows the same state under **Monitors**:

- monitor list with phase, schedule, repository, and summary counts
- detail page with open PR count, pending reviews, blocked items, merge-ready count, recent runs, and PR queue
- manual **Run** action for an immediate monitor run

### Decision events

Monitor events that record a decision carry the same three metadata fields:

| Field | Meaning |
| --- | --- |
| `decision` | `accepted`, `refused`, `held`, `blocked`, `acted`, or `failed` |
| `reason` | A reason code, such as `draft`, `repair_pr_budget_exhausted`, or `patch_path_not_allowed` |
| `policy` | The spec clause that decided, with its effective value when it is a scalar, such as `spec.repair.maxRepairsPerPR=5` or `spec.policy.protectedLabels`. Fixed rules that no setting changes are named `builtin:<name>`. Absent when GitHub state or a runtime failure decided |

Command intake writes `command_accepted`, `command_rejected`, or `command_blocked` for each label or API command. A label command that reaches a monitor for its repository but falls outside its target scope (a closed issue, issue targets disabled, or an excluded or missing required label) writes `command_rejected` with no command record. A finished repair writes `repair_succeeded`, naming the push's GitHub mutation record, or `repair_failed` with its reason. A branch update that does not complete writes `update_branch_failed`. Events that describe the monitor's own lifecycle, such as `run_started` or `item_selected`, carry no decision.

Event IDs are derived from the decision, so a step retried after a restart is recorded once. A `held` or `refused` decision is recorded once per item, head, reason, policy, command, and Task, not on every poll: an unchanged draft pull request has one `item_skipped` event however often the monitor polls it, and a new head is recorded anew.

### Audit a time window

To see what a monitor decided over a period, list its decisions with their command, Task, and GitHub mutation:

```bash
orka monitor audit example-app --since 24h
orka monitor audit example-app --since 2026-11-25T00:00:00Z --until 2026-11-26T00:00:00Z --decision refused,failed -o json
```

The CLI calls `GET /api/v1/monitors/repositories/{name}/audit`. `since` and `until` take a duration before now, such as `24h`, or an RFC 3339 time; `since` is inclusive and `until` exclusive, and either may be left out. `decision` keeps only the listed decisions. Records are newest first and include only events that record a decision. Each one carries the event's `decision`, `reason`, and `policy`; `command` with the command's intent, source, author, and status; `task` with the Task name; and `mutations` with each GitHub mutation's operation, status, and URL. A command or mutation of another monitor is shown by ID only. Up to `limit` records (default 50, at most 500) are returned per page, and `metadata.continue` resumes the next page. The token keeps the window the first request resolved, with an open or future `until` pinned to that request's time, so relative bounds such as `24h` don't move between pages and newer events don't shift them; a request with `continue` ignores its own `since` and `until`. A request reads at most 20 store pages, so a page can be short or even empty and still carry `metadata.continue`: only its absence means the window is exhausted, and the CLI table prints the token in that case instead of reporting no decisions. The route needs `list` on `repositorymonitors/audit` for the monitor.

## Review workspace context

The review Task is pinned to the exact PR head SHA with `workspace.intent: read`. Before creating it, the controller fetches the pull request identity, lists the pull request's changed files with their patches, and refetches the pull request to ensure the base, head, and head repository did not change during context assembly. The drift check runs even when the file listing failed, so a race fails closed instead of queueing a stale review; a GitHub read failure does not fail the run and instead marks the context `contextUnavailable`.

The controller embeds a bounded `orka.prReview.context.v1` payload in the prompt: at most 700 KiB encoded context, patch excerpts (at most 64 KiB encoded each) for the first 100 changed files, and path-only identity entries (`patchOmitted: "capped"`) for up to 2,000 changed files, with bounded paths/short metadata fields. Identities take precedence over patches inside the byte budget: patches are dropped first, and `truncated.files` is set only when the complete change set could not be represented — a missing identity, a compare listing shorter than the pull request's `changed_files` total (GitHub caps the compare file array at 300 entries), or an omitted patch that hides content the checkout cannot show (a removed file, a renamed file's previous contents, or deleted lines in any changed file). Because the checkout carries no Git metadata, the prompt then requires a non-`passed` verdict (`needs_human` or stricter). Patches and paths pass through the shared credential redaction before they are persisted in the Task prompt. The prompt treats titles, labels, paths, patches, and repository content as untrusted data and tells the reviewer to inspect the verified checkout whenever GitHub context is incomplete.

A delayed PR response can show an older commit while the current review is running or after it finishes. If a scheduled or workflow poll sees a different head within ten minutes of the last item update, Orka can check the branch ref. It checks only on the same branch in the monitored repository with the same base and no clearly newer PR timestamp. When the ref still points to the head under review or just reviewed, Orka leaves that review intact and waits for the PR to catch up. The timestamp alone neither suppresses a review nor triggers an item write. A real revert, an unrelated tip or a failed ref lookup follows the usual scheduling rules. Explicit commands, exact event runs and exhaustive passes keep their existing checks.

If an automatic full listing omits a PR with a queued review updated in the last ten minutes, Orka can check the PR directly before retiring it. It keeps the queued review only when the detail confirms the same open, eligible PR, author, branch and base and head commits in the monitored repository. This check does not grant readiness or start work. Requester-gated reviews, explicit commands, closed PRs and failed lookups follow the usual retirement rules.

For ordinary inventory reviews, the controller records `item_selected` before launching the Task. If the queued item write fails, a later poll can recover the original run for the same monitor, repository, PR and preceding review. Orka checks the author, source repository, source and base branches and both commit SHAs. If any of them change, the old run cannot retry with the same Task name. A new run can select the new comparison. Older selections without this information also need a new run. The `review_task_created` event binds the launch to a digest of the Kubernetes Task UID, name, namespace, ownership, labels, annotations and spec. The controller checks that digest and the current authorization before restoring the item. A title edit alone does not start a second review. A new head, a new review after expiry and an explicit review request can each start a new Task.

If the creation event was interrupted, Orka checks for the original Task before carrying an earlier review forward. A newly confirmed base merge cannot replace a full review that already started. Recovery still requires a matching Task, including the prompt and current permissions. When no Task started, the normal carry-forward and validation rules apply.

If the controller lacks a recorded launch and finds an existing Task with the predictable review name, it adopts it only when its spec is byte-identical to the freshly rendered review (including the diff context) or carries only the controller-shaped `contextUnavailable` envelope. Any other pre-existing Task fails the run.

The reviewer must not mutate the verified tree. Any unexpected workspace change fails read validation. GitHub review publishing, when enabled, happens later through the controller's deterministic publisher path; the ACP child has no GitHub mutation credential.

If `spec.validation.image` is configured, the review Task also receives the brokered `run_validation` tool. The reviewer inspects the repository and supplies one shell command. Orka creates one container Task with the configured image, the monitor's validation timeout (45 minutes unless `spec.validation.timeout` sets it, up to 90 minutes), and the same exact-head read-only workspace. The checkout init container finishes first. Orka then installs a deny-all NetworkPolicy before releasing the validation command. The reviewer cannot change the image, checkout, credentials, publication settings, or network policy. It can wait only for its own child Task through `wait_for_tasks` before returning the review result. On the Codex, Claude, OpenCode, and AgentKit runtimes one `wait_for_tasks` call waits up to ten minutes and returns as soon as the validation Task finishes, so a typical validation takes a handful of calls rather than a poll every half minute. A runtime whose MCP tool-call timeout Orka does not raise (Copilot, for example) keeps a 30-second cap per call, and the reviewer repeats the call until the validation Task is terminal.

The image is repository-specific, not language-specific. It must contain `/bin/sh` plus every compiler, linter, package manager, dependency, or infrastructure CLI that validation may need. The command cannot download modules, packages, providers, or contact cloud APIs. A Go repository that uses `golangci-lint` should point at a Go-based image with dependencies and `golangci-lint` installed. Repositories that run offline Terraform or Azure CLI checks should include those tools and required local data. Maintainers can build and publish that image once, then reuse it in the repository's monitor configuration.

Validation Tasks run with requests of 100m CPU and 512Mi memory, limits of 1 CPU and 2Gi memory, and a 45-minute deadline that also covers the checkout. A repository whose validation needs more can raise them on the monitor:

```yaml
spec:
  validation:
    image: ghcr.io/example/app-validation@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    resources:
      requests:
        memory: 2Gi
      limits:
        cpu: "4"
        memory: 8Gi
    timeout: 60m
```

Omitted values keep their defaults. The CPU limit may be 100m to 32, the memory limit 256Mi to 128Gi, each request must not exceed its limit, and the timeout may be 1m to 90m so the review that waits for validation stays alive. Orka freezes the effective values on each review Task when it creates it, so a monitor edit applies from the next review and does not fail a review in progress. Ephemeral storage keeps Orka's fixed bounds, and the cluster's ResourceQuota and LimitRange still apply.

Validation fails closed when configured. A reviewer that does not call the tool, a failed command, a non-terminal child Task, or a child Task whose image or checkout no longer matches the review cannot produce a `passed` or merge-ready result. Orka stores the image, command digest, status, and safe evidence in the durable review record. The validation binding retains the same SHA-256 command digest. By default, validation stdout and stderr are suppressed so repository or fixture secrets cannot enter Pod logs or result storage. A failure before workload execution is recorded as `unavailable`, and the same head remains eligible for a later review. No validation Task is required when `spec.validation.image` is empty; the review records validation as `not_run`.

An executed validation command that exits non-zero ends in one of two states:

- `failed`: the change broke validation. A `passed` review becomes `needs_changes`, and repair can address it.
- `environment_failed`: the validation environment, not the change, failed. This happens when the validation container is OOMKilled, or when the command exits with a code listed in `spec.validation.unavailableExitCodes`. A `passed` or `needs_changes` review becomes `needs_human` and is not repairable, because a repair would use the same validation environment. The head becomes eligible again if the head, validation image, or effective validation resources or timeout change. It can also become eligible after `spec.review.staleReviewTTL` expires or for up to two more passes when `spec.review.exhaustive` is on and the review added findings. Readiness reports `Validation environment failed; the validation image needs attention.`

```yaml
spec:
  validation:
    image: ghcr.io/example/app-validation@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    unavailableExitCodes: [3, 4]
```

Have the validation image's scripts exit with a reserved code between 3 and 124 for environment problems such as a missing tool or a stale cache, and list those codes. Codes 0-2 can't be listed because ordinary tool failures use them, and codes 128 and above encode signals. 125 can't be listed either: Orka reserves it for a validation wrapper that could not start the command, which is recorded as `unavailable`, so a command's own exit 125 is reported as exit 1. When the command executed and failed, the validation Task records the worker container's exit code and termination reason in `status.executionOutcome.exitCode` and `status.executionOutcome.terminationReason`.

## Review results

### Validation output tail

A failed validation otherwise reports only its exit status, so neither the reviewer nor a repair Task can see which test or lint step failed. Set `spec.validation.outputTailBytes` to keep the last part of the command's combined stdout and stderr as evidence:

```yaml
  validation:
    image: ghcr.io/example/app-validation@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    outputTailBytes: 4096
```

- The value is capped at 4096 bytes, the most the kubelet keeps of a container's termination message. `0`, the default, keeps nothing. The stored text and its label together stay within 4096 bytes, so at the maximum setting about 60 fewer bytes of output are kept.
- The validation container redacts the buffered output before keeping a tail of at most N bytes that starts at a line boundary. If the capture buffer wraps, the worker discards the captured text because the missing prefix may contain redaction context. If no whole line fits, it does not keep a fragment. In either case it writes a truncation marker to its termination message if the marker fits, otherwise nothing. The controller redacts and bounds the text again, and may omit output when no whole line fits alongside the label.
- The value is recorded when `run_validation` binds the command, so editing the monitor doesn't change a validation that is already running.
- The capturing process and its threads count against the validation process limit, leaving the command a few fewer. It also reaps orphaned descendants of the command, as the shell did before.
- The reviewer sees the tail through `wait_for_tasks`. The review record's validation evidence and the repair Task's `validationEvidence` carry it under the heading `Last N bytes of validation output (untrusted, redacted):`. A published review quotes it with the rest of the evidence after the usual sanitization.
- The text comes from the pull request's own code, so treat it as untrusted. It never decides the validation status; the controller still derives that from the Task outcome.
- Redaction is best-effort and pattern-based. It can miss or only partly redact even common formats, such as an unquoted credential with spaces. It also cannot reliably identify disguised credentials or values printed without their keys. The termination-message file is not a security boundary: the validation command can write to it directly, and those writes can appear in Pod status if the supervisor cannot replace them. Do not print secrets; enable the option only for repositories whose validation output you would accept in a review comment.

Review tasks must return a JSON object with schema version `orka.prReview.v1`. The controller validates the repository, PR number, and exact head SHA before accepting the result. When validation is configured, the controller also verifies the child validation Task independently of the reviewer's reported test status. Accepted results are stored as immutable review records and copied onto the current monitor item.

Valid review verdicts are:

- `passed`
- `needs_changes`
- `needs_human`
- `security_sensitive`
- `skipped`

Orka decides between `passed` and `needs_changes` itself, from the open findings: any open finding at `spec.review.blockingPriority` (default `P1`) or above means `needs_changes`, whatever the reviewer's own verdict. When the two differ, the summary says so. The reviewer's `needs_human`, `security_sensitive`, and `skipped` verdicts stand. The threshold is applied when a review is recorded, so changing `blockingPriority` affects reviews from then on; push a commit or send a `review` command to re-evaluate a pull request that was already reviewed.

### Comment images

Review and issue comments show states and priorities as small image badges. While Orka is working on an issue or waiting on someone, its status comment also opens with a status panel in light and dark versions, linked to this documentation. The issue status track ends at Pull request; it does not track merges. Links show as buttons in light and dark versions: **View pull request** under the status track once Orka has opened a pull request for the issue, **View thread** on a finding that an earlier review thread already raised, and **View question** on Orka's answer to a question. The images are SVG files published with this documentation under `https://orka-agents.github.io/orka/bot/v1/`, and the controller links to them by default. GitHub fetches comment images anonymously through its image proxy, so any other host must be public. On GitHub Enterprise Server or a network that can't reach `orka-agents.github.io`, host your own copy or turn images off.

To serve your own copy, publish the files in `website/static/bot/v1/` at a public `https` address and set the Helm value `controller.repositoryMonitorCommentAssetBaseURL` to it. Without Helm, use the controller flag `--repository-monitor-comment-asset-base-url` or the `ORKA_REPOSITORY_MONITOR_COMMENT_ASSET_BASE_URL` environment variable; the flag takes precedence.

To turn images off, set the value to an empty string, for example `--set-string controller.repositoryMonitorCommentAssetBaseURL=`. Comments then show text labels such as **Changes requested** and `P1`, plain links instead of buttons, and no status panel. An address that isn't plain `https`, or that has credentials, a query or a fragment, also falls back to text labels.

### Follow-up reviews

Each accepted review stores the pull request's record of findings: every finding Orka has tracked, with a stable ID and a status of open or fixed. With `spec.review.trigger: push` (the default), every new head is reviewed:

- **The first review** of a pull request, or of a head that rewrote history (a rebase or force-push), is a full review. So is the review after one whose diff context was unavailable or truncated, since a follow-up review would never check the part it missed.
- **A follow-up review** covers a head that builds on the last reviewed head. The reviewer sees the whole pull request, the changes since the last review (only the pull request's own files, so changes merged in from the base branch are not reviewed again), and the open findings. It reports whether each open finding is fixed, in a `previousFindings` list of `{"id", "status"}` entries, and reports only new defects the changes introduce or expose. A new finding that restates an open one (same file and a nearby line, or the same title) is dropped.
- **Findings outside the new changes** count only at `P1` or above; lower ones are listed under "Outside the new changes, not blocking".
- **A re-review of an unchanged head**, such as a `review` command, can add findings but cannot mark any fixed, so the verdict does not flip without a code change.

The published review lists the open findings (marking those open since an earlier commit) and the findings fixed in this commit. Inline comments go only on findings first reported at this head, so earlier findings keep their original threads. When a follow-up review finds a finding fixed, Orka prefixes its inline comment with "**Fixed** in `<commit>`" and resolves the comment's thread. It only touches comments on reviews it published, marks each finding once, and a GitHub failure here does not hold up the review; inventory polls retry a failed attempt every five minutes for an hour after the review while its head is current. Unless `review.publish.postSecuritySensitive` is set, it never marks a finding from a security-sensitive review, since the note would link the finding to its fix.

With `spec.review.exhaustive: true`, a full review repeats on the same head until a pass finds nothing new, at most three passes, so follow-up reviews start from every finding instead of uncovering them one round at a time. Each pass sees the findings already recorded and reports only additional ones. Until the last pass, the head does not count as reviewed: readiness and repairs wait, and only the last pass is published, with every finding. With `review.requireGreenCI`, only the first pass waits for green CI, so CI that fails between passes does not stall the chain. Follow-up reviews run once.

A follow-up review carries the whole pull request's patches next to the changes since the last review, and the runtime resends that prompt on every model call. With `spec.review.incrementalContext: deltaOnly`, it embeds patches for files changed since the last review and for files with deleted lines, which cannot be recovered from the checkout. It lists the other previously reviewed files by path, status and line counts with `patchOmitted: incremental`; the reviewer reads them from its checkout. Orka still embeds the whole pull request when the new changes touch more than 30% of its changed lines, when either context is truncated or unavailable, and for full and same-head reviews. If the changes since the last review exceed the comparison budget, Orka reviews the whole current pull request and rechecks open findings. Both modes rescan when the base tip or merge base changes, when the previous merge base is unknown, or when patches outside the comparison no longer match. In the default mode, unchanged added or copied files with no deletions can be read from checkout even when GitHub omits their patches. The default stays `full` until an evaluation shows `deltaOnly` finds the same defects.

Each review asks the reviewer to report a defect that repeats a pattern once, naming the pattern and listing every other place it occurs, and each repair asks the repairer to fix every listed instance, so one round can fix a whole class of defect.

With `spec.review.maxRounds`, Orka stops a pull request that keeps failing review from cycling indefinitely. It counts the heads reviewed since the pull request's last passed review, counting several reviews of one head once and skipping failed or stale reviews. When a `needs_changes` review is of the head that reaches the limit, Orka records `needs_human` instead and prefixes the summary with a note asking the author to reconsider the approach. The findings stay open and published, but automatic repair of review findings stops; CI repair is unaffected. A later passed review resets the count, unless a later review of the same head, such as another exhaustive pass, did not pass. The limit is unset by default; `3` is a reasonable starting point.

A review attempt that fails (the review Task failed or was cancelled, or its result was missing or malformed) is retried with backoff instead of on the next inventory poll. While a head is backing off it is skipped with reason `review_backoff` and readiness stays pending with the time of the next attempt. The first retry waits `spec.review.failedAttemptBackoff` (default `1m`); each further failure doubles the wait up to `spec.review.maxFailedAttemptBackoff` (default `1h`), with up to 25% jitter that stays within the cap. The backoff sets when a retry becomes due; the retry itself runs on the first inventory poll or repository event after that, so a monitor that only polls every 30 minutes retries on that schedule. After `spec.review.maxFailedAttempts` (default `3`) failures in a row on one head, Orka records `needs_human` with skip reason `review_failed_repeatedly`, emits a `review_failed_repeatedly` event, reports failure in the readiness status, and stops reviewing that head automatically. Orka counts the failures from the head's stored review records: any other review result on the head ends the run of failures, a `review` command on the pull request starts the count again, and a new head starts with no failures.

A `needs_human` review with no security concerns whose required validation was `unavailable` is also retried with this backoff, so a validation outage no longer starts a new review on every poll. It applies when the findings ledger is empty or contains only fixed findings and the validation image, effective resources, and timeout still match the current configuration. These reviews never count toward `spec.review.maxFailedAttempts` and never stop review of the head, and like any other result they end a run of failed reviews: the wait grows up to `spec.review.maxFailedAttemptBackoff`, and the head is reviewed again each time the wait elapses, so it recovers on its own once validation is available. They do not mark the head reviewed or merge-ready. Validation on a head pushed by a successful Orka repair keeps its separate `spec.repair.maxValidationRetries` budget.

With `spec.review.trigger: open`, Orka reviews each pull request once; later heads are reviewed only on a `review` command or, with [`review.requesters`](#limit-who-can-request-reviews) set, when an admitted account adds a review label again. `staleReviewTTL` still applies to the reviewed head, so an unchanged head is reviewed again once its review is older than the TTL; leave the TTL unset for strictly one review per pull request. Pull requests that automatic repair may fix are still reviewed on every push, because each pushed fix needs a review.

A head that only brings in base branch changes keeps the last review. With `spec.review.carryForward: mergeOnly`, the default, Orka compares the pull request's own diff at the new head with the diff the last review saw. When the new head's commit merges the current base tip into the last reviewed head, every file has the same status and the same complete patch, hunk line numbers included, and the base changes touch no file the pull request changes, Orka records the earlier verdict and open findings for the new head and starts no review Task. The comparison fails closed: a changed or shifted patch, a context line the merge changed, a conflict resolution, a base change to a file the pull request touches, an added or renamed file, a missing or truncated patch, a head that isn't a merge of the current base tip, or a rewritten history gets a review. Only `passed` and `needs_changes` reviews whose verdict follows from their findings are carried; a security-sensitive review, an open security-sensitive finding, a `needs_human` review, a review that did not see every change, a `review` command and an admitted review request always get a review, and a monitor with `staleReviewTTL` set doesn't carry. With `spec.validation.image` set, Orka still validates the new head: it starts a short validation-only Task that runs `run_validation` and nothing else, and the carried verdict is downgraded like any review's when validation fails or doesn't run. A carried review isn't published as a new GitHub review, isn't a round for `spec.review.maxRounds`, and is recorded with a `review_carried_forward` monitor event that names the review it came from. Readiness reads it like any other review of the head, so the readiness status still waits for the head's own CI. Set `carryForward: none` to review every head.

### Review metrics

The controller exports three Prometheus metrics for judging whether reviews converge and how noisy they are:

- `orka_repository_monitor_reviews_total{mode, verdict}` counts review records by review mode (`full`, `incremental`, or `same_head`) and recorded verdict, rejected reviews included.
- `orka_repository_monitor_review_findings_total{priority, outcome}` counts findings when first `reported` and when a later review marks them `fixed`. A low fixed-to-reported ratio suggests findings that authors do not act on.
- `orka_repository_monitor_review_rounds_to_pass` records, at each pull request's first passed review, how many heads were reviewed to get there. Orka also records a `review_first_passed` monitor event with the count, which keeps later passes, including a `review` command on an already passed head, from counting again; an exhaustive pass that another pass will extend does not count. Its `le="1"` bucket divided by its count is the share of pull requests that passed on their first reviewed head; its sum divided by its count is the mean.

These metrics have no per-monitor labels, and like other Prometheus counters they reset when the controller restarts.

For status summaries, open PRs with `needs_changes`, `needs_human`, `security_sensitive`, stale, failed, or skipped review state count as blocked items. Open PRs with queued review work count as pending reviews.

If a review task fails, is cancelled, returns malformed JSON, or returns a stale head SHA, the controller records a rejected review result and leaves an audit event explaining why. If GitHub publishing is enabled, the controller performs publish-time safety checks immediately after ingestion: it refetches the PR, requires the PR to remain open on the monitor base branch and exact reviewed head SHA, rejects draft or protected-label PRs, skips duplicate same-head publications using Orka publish records and hidden GitHub markers, neutralizes mentions in rendered text, and never posts `security_sensitive` results unless explicitly configured.

If GitHub returns HTTP 401 during publication, the controller records `github_authentication_failed` and retries after the existing five-minute publish cooldown. Each attempt reloads `spec.forgeCredentialRef`, so refreshing an expired GitHub App installation token lets the controller publish the completed review without running the reviewer again. Every retry repeats the PR safety and duplicate checks. Orka does not refresh the token itself; an invalid or revoked credential continues to fail until replaced. Non-rate-limited HTTP 403 and HTTP 404 responses remain terminal permission failures. Older attempts already recorded as `github_permission_denied` are not automatically reclassified.

## Issues

Repository monitors can also inventory open GitHub issues when `spec.targets.issues.enabled: true`. Issue inventory excludes GitHub issues that represent pull requests, stores the item as `monitor_items.kind = issue`, and records an issue content digest over human-controlled inputs: issue number, title, body, and non-`orka:*` / non-`orka-state:*` labels. Orka-authored command labels and state labels therefore do not stale issue plans or future issue workflow artifacts.

A monitor can be run against one exact issue without retiring unrelated inventory:

```bash
orka monitor run orka-main --target-kind issue --target-number 123 --namespace orka-system
orka monitor issues list orka-main --namespace orka-system
```

Label commands — `orka:implement` to start the workflow and `orka:pause` to hold an item —
are covered in [Issue-to-PR automation](issue-to-pr-automation.md#start-from-a-github-label).
Maintainers can start the same issue intents with a comment such as `/orka plan`, or ask a
read-only question about an issue or pull request with `/orka ask`; see
[Start from a comment](issue-to-pr-automation.md#start-from-a-comment).
Guard labels from `spec.policy.protectedLabels` and `spec.policy.pauseLabels` record blocked
commands and do not queue work.

Inspect command intake with:

```bash
orka monitor commands list orka-main --namespace orka-system
orka monitor commands get '<command-id>' --namespace orka-system
```

### Triage, research, planning, and implementation

`orka:implement` runs planning when a required ready plan is missing, then continues to implementation if policy permits it. Triage and research are ad hoc API/CLI operations:

- `triage` API/CLI command creates a read-only issue triage task and stores an `issue_triage` action record.
- `research` API/CLI command creates a read-only issue research task and stores an `issue_research` action record.
- `plan` API/CLI command creates a read-only planning task and stores an `issue_plan` action record. Unresolved plans block implementation with a reason.
- `orka:implement` creates an implementation task only when policy permits it. By default, implementation requires a ready plan; otherwise Orka queues planning first.

Issue action tasks are bound to the issue snapshot digest. Result payloads with mismatched issue numbers or stale digests are recorded as stale/failed action records instead of advancing workflow state.

Implementation Tasks use `workspace.intent: write`, a controller-selected push branch (`spec.issueWorkflow.implementation.branchPrefix`, default `orka/issue`), and the four explicit credential roles above. The ACP child edits only the sanitized workspace and receives no Git or forge credential. After prompt completion, the separate Workspace Publisher freezes and validates the delta, performs the exact publication, independently verifies the remote, and records a non-secret `status.delivery` receipt.

The controller advances the workflow only from a `VerifiedExact` delivery whose publication repository, branch, expected commit, verified remote SHA, prior remote SHA, and artifact digest all match the Task contract. Missing, conflicting, superseded, cancelled, credential-blocked, or otherwise unverifiable delivery is recorded as a blocked implementation. After verified publication, the controller uses `forgeCredentialRef` to create or reuse the pull request with a deterministic Orka-rendered body.

Inspect action records with:

```bash
orka monitor actions list orka-main --namespace orka-system --kind issue --number 123
orka monitor actions get '<action-id>' --namespace orka-system
```

## PR repair and readiness

The controller starts bounded repairs automatically when enabled. Ad hoc PR commands can request the same operations:

- `review` API/CLI command queues an exact-head review run.
- `fix` API/CLI command queues a repair task on the current PR head branch. Fork PR heads require [`repair.allowForkPullRequests`](#pull-requests-from-forks).
- `fix_ci` API/CLI command queues a CI repair task using the same repair path. Automatic CI repair only fixes checks the pull request broke: a check that also fails on the pull request's base commit is left alone.
- `update_branch` API/CLI command queues a base-update repair task and allows empty push-branch updates.

Repair Tasks are exact-head write Tasks: `workspace.ref` and `workspace.expectedRemoteSHA` bind the selected PR head, and publication targets that same branch. A repair succeeds only with a matching `VerifiedExact` delivery receipt. An `update-branch` no-change result is accepted only after the controller independently verifies that the exact PR head contains the requested base revision. Successful repairs clear stale review state so the next exact-head review can recompute readiness. By default, a PR with a passed exact-head review and no active repair is surfaced as merge-ready; GitHub owns the merge decision.

For ten minutes after a successful repair, a poll that still sees the previous commit on the PR checks the branch ref. If the ref confirms the delivered commit, Orka defers automatic work on the stale PR and leaves the current review intact. For a branch in the monitored repository, this also covers several successive repairs when the base is unchanged and the recorded pushes form an uninterrupted sequence to the live branch tip. When the branch ref confirms a reset to the pre-repair commit, the usual scheduling rules apply immediately. A failed ref lookup also leaves scheduling unchanged.

A contributor may push again before the PR shows the repair. During the first 30 seconds after delivery, a scheduled or workflow poll can wait for the next poll if the ref shows a third commit while the PR still shows the original one. This requires a single recent repair push, an open item with the successful delivery, the same repository and base, and no requester policy. Orka reuses the branch lookup and never launches a review from that ref alone. If the disagreement persists past the first workflow interval, ordinary scheduling resumes. Explicit commands keep their existing checks.

Repair Tasks follow the same path limits as issue implementation. A repair may not change repository control paths (`.github/workflows/`, `config/rbac/`, and `charts/` paths that contain `secret`), and when `spec.issueWorkflow.implementation.allowedPaths` is set, it may change only files that match those patterns. Orka checks the repair's changes before publishing them, so a repair that breaks either rule pushes nothing and fails with `patch_path_denied` or `patch_path_not_allowed`.

Repairers run in Orka's built-in runtime image, which has no language toolchains, so by default a repair cannot build or test its change before Orka publishes it. `spec.validation.image` checks only the next review of the pushed head. Give the repairer Agent a [toolbox](./toolboxes.md) with the repository's build and test tools, available offline, so it can run them before finishing.

### CI evidence for repairs

A `fix_ci` repair prompt carries CI evidence for the exact PR head next to the check names. `failingChecks` names the checks the PR broke and `baseFailingChecks` the checks that also fail on the base commit. `failingCheckEvidence` (schema `orka.prRepair.ciEvidence.v1`) describes each failing check in `failingChecks`:

- Check runs: check-run ID, app slug, name, status, conclusion, link, and up to 10 annotations (path, start and end line, level), failures first.
- Commit statuses: context, state, and link. Statuses have no output or annotations.
- Check runs that have not completed, listed in `pendingChecks`.

Every entry has an `availability`: `available`, `truncated` (the `truncated` list names the bounded fields), `unavailable` or `rate_limited` (with a `reason` such as `github_api_status_404`), `unsupported` (commit statuses), or `stale` (GitHub reported the check for another commit; its output is left out). When the CI lookup itself fails, the prompt still runs: `failingCheckEvidence` has no checks and its `reason` says why. A rate limit stops further annotation reads. Evidence never fails or delays a repair.

By default, evidence is structured only and `failingCheckEvidence.textOmitted` is `true`. CI tools write check output, annotation text, and commit status descriptions, and they can print credentials that GitHub does not mask, such as a password in a shell trace or a registry config dump. So none of that free text reaches the prompt: no `output.title`, `output.summary`, or `output.text`, no annotation title, message, or `raw_details`, and no status description. Links are kept only when they point to a check run or GitHub Actions run, attempt, or job of the monitored repository on `github.com` (`https://github.com/OWNER/REPO/runs/ID` or `https://github.com/OWNER/REPO/actions/runs/ID[/attempts/N][/job/ID]`), without their query or fragment. Any other link is left out whole, path included, in every mode: a commit status `target_url` on an external CI server, or a link on a GitHub Enterprise host.

To include the free text, set `spec.repair.ciEvidence.text: true` (and optionally `spec.repair.ciEvidence.jobLogs: true` to also fetch bounded, redacted tail excerpts from failing GitHub Actions job logs; requires Actions read permission on `spec.forgeCredentialRef`):

```yaml
spec:
  repair:
    enabled: true
    ciEvidence:
      text: true
      jobLogs: true
```

With `text: true`, check runs also carry `title`, `summary`, and annotation `title` and `message`, and commit statuses carry `description`.

:::warning
Opting in can expose credentials. The text is stored in the repair Task's `spec.prompt`, which anyone who can read Tasks in the monitor's namespace can see, and it is sent to the model provider of the repairer agent. Orka redacts the credential shapes it recognizes, but redaction is best effort and cannot recognize every credential a CI tool prints. Turn it on only where Task readers and the model provider may see your CI output, and mask secrets in CI.
:::

When the text is included, Orka strips ANSI escapes, control, and format characters, then redacts or withholds credential-shaped text before it bounds the text on line boundaries. This covers well-known token prefixes, `Authorization` headers in any common scheme, including quoted, JSON, and Go `http.Header` forms, and tokens and header values wrapped or backslash-continued across lines. It also withholds whole PEM blocks and the whole multi-line value of a credential key: a YAML block scalar (`password: |`), a value continued on indented lines, or a quoted value through its closing quote, even behind a diff marker. Whole lines are also withheld when they carry command-line passwords (`--password`, `docker login -p`, `curl -u user:password`), `auth` fields (`.npmrc` `_auth`, Docker config `auth`, `*_AUTH=`), kubeconfig client key data, connection-string keys, webhook URLs, or a `::add-mask::` workflow command. Withholding is conservative: a line next to a credential may be withheld with it.

Known limits of redaction, each of which can leave a credential in the text:

- Values split from their option or key across lines, as with `--password \` and the value on the next line, or a value wrapped over several lines inside a quoted argument.
- Quoted or serialized forms the checks do not parse, such as a quoted option name (`'--password' 'VALUE'`), a password with leading spaces, or JSON-escaped config (`\"auth\":\"VALUE\"`).
- Multi-line values under keys or forms it does not list, such as `pwd:`, tagged quoted scalars (`!!str "..."`), a block whose lines carry a timestamp prefix, or an `auth` value on the line after its key.
- Short values: a short token after an unknown `Authorization` scheme, or a short base64 `_auth`.
- Connection-string keys written as `AccountKey="VALUE"` or `AccountKey: VALUE`.
- Any credential in a shape that is not a recognized token prefix, header, assignment, or command option.

The prompt tells the repairer that CI output is untrusted data, separate from review findings and from Orka's instructions.

Evidence limits:

| Limit | Value |
| --- | --- |
| Checks with evidence | 10 (more are counted in `omittedChecks`) |
| Pending checks | 10 (more are counted in `omittedPendingChecks`) |
| Check runs whose annotations are read | 5, at most 2 pages of 50 annotations each |
| Annotations kept per check | 10 |
| `output.summary`, with `text: true` | 1,536 bytes and 30 lines |
| Annotation message, with `text: true` | 512 bytes and 8 lines |
| One entry, as indented in the prompt | 4 KiB |
| All entries, as indented in the prompt with their separators | 16 KiB, pending checks included; entries that do not fit are counted as omitted |
| Time for annotation reads | 20 seconds |

The repair Task's prompt freezes the evidence for that attempt. If Orka retries the handoff after the Task was created, it reuses the evidence in the Task's prompt rather than reading GitHub again. The repair work action's metadata records `ciEvidenceDigest`, `ciEvidenceIDs`, and `ciEvidenceAvailability`, and so does the `repair_task_created` monitor event. Reading check runs and annotations uses the `forgeCredentialRef` token and needs Checks read access.

### Commit identity, DCO sign-off, and SSH commit signing

By default, Orka's clean-room publisher commits as `Orka Publisher <publisher@orka.ai>` without a signature or DCO trailer. For repositories that enforce DCO (`Signed-off-by`) or verified commit signatures, configure `spec.commit`:

```yaml
spec:
  commit:
    authorName: "Orka Bot"
    authorEmail: "orka-bot@example.com"
    signOff: true
    signingCredentialRef:
      name: repo-monitor-commit-signing-key
```

- `authorName` and `authorEmail` override the Git author and committer identity on repair and implementation commits.
- `signOff: true` appends `Signed-off-by: <authorName> <<authorEmail>>` to every commit message.
- `signingCredentialRef` references a distinct Kubernetes Secret in the monitor namespace containing an unencrypted OpenSSH private key (`ssh-ed25519` or `ssh-rsa`) under `signingKey` (or `key` / `id_ed25519`). Register the matching public key as a GitHub SSH signing key for the bot account. The controller validates and binds the Secret reference in memory, and the clean-room publisher fetches the key in memory during `publication.prepare` to produce deterministic OpenSSH `SSHSIG` signatures — it never enters the ACP runtime Pod or disk.

### External review comments (humans and review bots)

By default, `fix` repairs address only Orka's own review findings. To also read, fix, reply to, and optionally resolve unresolved review threads from human reviewers and allowlisted review bots (such as `coderabbitai[bot]`), enable `spec.repair.externalComments`:

```yaml
spec:
  repair:
    enabled: true
    externalComments:
      enabled: true
      requireAuthorPermission: write
      allowedBots:
        - coderabbitai[bot]
      replyOnFix: true
      resolveBots: true
      resolveOnFix: false
```

- Human review-thread authors must hold at least `requireAuthorPermission` (`write`, `maintain`, or `admin`, default `write`) on the repository. Unaffiliated accounts are ignored before any comment enters a repair prompt.
- Bot accounts are admitted only when explicitly listed in `allowedBots`.
- After the repair commit is verified (`VerifiedExact`), Orka posts an idempotent reply referencing the pushed commit SHA on each addressed thread, and resolves threads only when allowed (`resolveBots` for allowlisted bots, `resolveOnFix` for human reviewers).
- A reply that fails, or that Orka cannot confirm because the controller stopped mid-write, is retried by later reconciles with a growing backoff for up to 24 hours, only while the Task that made the repair still exists. Before replying again, Orka looks on the thread for a reply it already wrote, so a retry never posts a second one. A delayed retry never resolves a thread, because the thread may have changed since the repair; a resolution that failed is left for a reviewer or the next repair.
- For immediate pickup without waiting for the polling interval, also subscribe your GitHub webhook to `Pull request reviews` (`pull_request_review`) and `Pull request review comments` (`pull_request_review_comment`) events.

### Let a head settle before repair

By default Orka acts on whatever has arrived at each poll, so a `fix` repair can start while checks are still running, and findings and CI failures go to separate repair rounds. Set `spec.repair.settle` to wait for the head to settle and then repair everything in one round:

```yaml
spec:
  repair:
    enabled: true
    settle:
      quietPeriod: 2m
      reviewerGrace: 10m
      maxWait: 45m
```

A head is settled when no new head has been pushed for `quietPeriod`, every check run and commit status on it has completed (the monitor's own readiness status never counts), and every login in `spec.repair.externalComments.allowedBots` has submitted a review on it or `reviewerGrace` has passed since the push. A head is also settled once `maxWait` has passed since the push, and Orka then goes ahead with whatever has arrived; checks still running are listed as `pendingChecks` in the repair prompt. Settling is off unless the `settle` block is set, and `maxWait: 0` turns it off.

- Reviews wait for the quiet period and the reviewer grace, not for CI.
- A settled head with review findings or unresolved external threads gets one `fix` repair whose prompt also carries the checks the pull request broke. `fix_ci` alone is used only when there are no findings or threads. `update_branch` still comes first and is not delayed.
- While a head settles, the item's skip reason is `settling`, the readiness status description says what it waits for (for example "Waiting for 3 checks and 1 reviewer"), and an `item_skipped` event records the earliest deadline. The controller queues a run for that deadline, so a setup that relies on webhooks never waits for an event that may not come.
- The push time comes from GitHub's own timestamps: the earliest check suite on the head, or a force-push event on the pull request timeline when the head has no check suite. When GitHub reports neither, Orka falls back to the head commit's date only if it is within the last `maxWait`, so a commit date can shorten a wait but never extend it; with no usable time, for example a repository without CI, Orka acts as it does without settling. A timestamp in the future counts as now.
- Settling applies only to pull requests in the repair scope (all pull requests, or those with `repair.includeLabels` or `repair.ciOnlyLabels`). Once a head is past `maxWait`, deciding whether to act on it makes no extra GitHub reads; building a repair prompt still reads the checks so it can list the ones still running.
- `fix`, `fix_ci` and `review` commands sent through the API run straight away.

### Clean-room rebase for `update_branch`

By default, `update_branch` calls GitHub's `PUT /pulls/{number}/update-branch` endpoint (`spec.repair.updateBranchStrategy: merge`). For repositories that require linear history without merge commits, set `spec.repair.updateBranchStrategy: rebase`:

```yaml
spec:
  repair:
    enabled: true
    updateBranchStrategy: rebase
```

In `rebase` mode, Orka replays the PR's linear commit chain onto the base commit inside the clean-room publisher (preserving commit authors, optionally appending DCO `Signed-off-by` trailers and re-signing with `spec.commit.signingCredentialRef`) and pushes with exact `--force-with-lease`. If any commit conflicts or contains a merge commit, the rebase aborts fail-closed without mutating the remote branch.

### Pull requests from forks

By default, repairs only push to branches in the monitored repository, and a PR from a fork is blocked with `fork_pr_repair_not_writable`. Set `spec.repair.allowForkPullRequests: true` to also repair fork PRs whose authors [allow edits from maintainers](https://docs.github.com/en/pull-requests/collaborating-with-pull-requests/working-with-forks/allowing-changes-to-a-pull-request-branch-created-from-a-fork). The repair Task then clones the fork and publishes to the fork's head branch, with the same exact-head and `VerifiedExact` checks. If the author turns maintainer edits off, the repair is blocked with `fork_pr_maintainer_edits_disabled`.

GitHub reports the maintainer-edit setting only when Orka reads a single pull request, which repair always does before it starts; pull request list responses omit it and never count as writable. GitHub still authorizes every push: the publication credentials must be able to read the fork and push to it, which GitHub allows only for accounts with push access to the monitored repository.

## GitHub merge readiness

Managed workflows with `review.publish.enabled: true` publish the commit status `orka/<namespace>/<monitor-name>/ready` on the exact PR head. Require this status context together with your normal CI and approving-review rules. A GitHub App is not required.

The controller uses `forgeCredentialRef` for both status writes and readiness reads, including PR inventory and check runs. For private repositories, classic personal access tokens and OAuth tokens need the [`repo` scope](https://docs.github.com/en/enterprise-cloud@latest/apps/oauth-apps/building-oauth-apps/scopes-for-oauth-apps). `repo:status` alone cannot read private PRs or check runs. Fine-grained credentials need Commit statuses write, [Pull requests read](https://docs.github.com/en/rest/pulls/pulls#list-pull-requests), and [Checks read](https://docs.github.com/en/rest/checks/runs#list-check-runs-for-a-git-reference); publishing reviews also requires Pull requests write.

Reserve this context for Orka. Orka excludes only status IDs persisted in its mutation audit when evaluating CI, including peer monitors, so readiness cannot wait on itself. Check-run IDs are never excluded.

The status stays pending or failed while review, validation, or repair is incomplete. Statuses are commit-scoped: when multiple open PRs on the monitored base branch share a head SHA, all must be ready before that commit receives success. A paused or unreviewed peer blocks the shared status. A new head requires new evidence. Repair defaults to at most five attempts per PR and two per head; explicit lower limits are honored. Workflow polling observes CI and completed Tasks without requiring another command label.

GitHub holds workflow runs for some pull requests from forks until a maintainer approves them, and a held run reports no check run. When a commit has a held run and no failed check, the readiness status reads "Waiting for a maintainer to approve the CI workflow runs for this commit." This includes commits Orka pushed while repairing a fork pull request. Detecting held runs needs Actions read access (classic tokens: `repo`); a credential without it keeps the previous behaviour.

GitHub merges only when its per-PR auto-merge setting is enabled and all required conditions pass. When disabled, the PR remains open and merge-ready. Orka never calls the merge endpoint or changes the auto-merge setting. There is no sensitive label or additional merge-approval classifier.

## API and authorization

Repository monitor endpoints live under `/api/v1/monitors/*` and require normal Orka API authentication. With ServiceAccount tokens, the API checks Kubernetes RBAC for each route. The Helm chart's `orka-client` ServiceAccount already has every monitor permission, so a short-lived token for it is enough:

```bash
TOKEN=$(kubectl -n orka-system create token orka-client --duration=30m)
```

For a narrower identity, bind the Kustomize bundle's `orka-api-editor-role`, or grant `create` on `repositorymonitors/commands` and `repositorymonitors/runs` plus `patch` on `repositorymonitors` to send commands, and `list` on `repositorymonitors/items` and `get`/`list` on `monitorcommands` to read the results. The [permission inventory](../reference/api-authorization.md#grant-access) lists every route.

When context-token authorization is enabled, monitor reads require `orka:monitors:read`, monitor CRUD requires `orka:monitors:write`, and manual run creation requires `orka:monitors:operate`.

Context-token `tctx` constraints can also restrict monitor access by namespace, repository URL, branch, reviewer Agent, or allowed Agent set.

See [API Reference](../reference/api-reference.md#repository-monitors) for endpoint details.

## Limits

- GitHub is the only supported provider.
- Pull requests and issues are supported targets; commit monitoring is rejected.
- Reviewer Agents must use a built-in `claude`, `codex`, or `opencode` runtime and omit
  `spec.secretRef`; provider credentials come from the controller-managed runtime proxy and
  never enter the Task spec. Codex reviewers are confined by the RuntimeSession boundary:
  the controller rejects elevation requests, the supervisor mediates file writes, and any
  turn that modifies the workspace fails read-intent validation.
- Review publishing supports only neutral `COMMENT` reviews, and at most one published review per pull request head. With `sameHeadPolicy: update`, a later review of the same head that reaches a different verdict rewrites that review's summary instead of being dropped.

## Prompt-orchestrated monitors

Before RepositoryMonitor existed, the chat tool `create_pr_monitor` created a scheduled AI
Task that reviewed pull requests. It still works, but it keeps none of the durable per-PR
runs, items, review records, publish records, or audit events described on this page. Its
parameters, repository scoping, and review markers are documented under
[`create_pr_monitor`](../reference/built-in-tools.md#create_pr_monitor).
