# 79. Token budgets as a schedulable resource

Date: 2026-12-04

## Status

Proposed. This record makes model tokens a namespaced resource that Orka admits, queues and reports, in the way Kubernetes treats CPU and memory with ResourceQuota and Pod priority.

It lands in two phases:
- **Phase 1:** token quotas, admission, queueing and visibility.
- **Phase 2, after #159:** money limits priced from #159's `ModelCatalog`, and a hard per-Task ceiling. Phase 2 lands with #159 because it needs that catalog and the worker meter #159 describes.

This record builds on #159 and doesn't replace it. #159's Model Router proposes a `ModelCatalog` with prices and a conserved, per-subtree monetary ledger. This record adds a windowed quota over aggregate consumption. #159's routing, subtree allowances and outcome-based escalation stay with #159.

Related records:
- The usage `role` field in [ADR 0073](0073-agent-advisor-consult-tool.md), which separates advisor tokens.
- The supervisor meter in [ADR 0078](0078-pull-not-push-agent-context.md). It is deferred, and this record doesn't depend on it.
- [ADR 0067](0067-code-comment-decisions-storage.md), "Contract revisions gate mandatory obligations", for how an optional storage family is announced.

## Context

Orka records model usage but never acts on it.

What exists today:
- **Usage records.** Every model call or ACP attempt becomes a `storagev1.UsageObservation` with input, output, cached-input and cache-write tokens, a provider and a model (`pkg/storage/v1/usage.go`). Execution events are attributed to these records in `internal/usage/attribution.go`.
- **Task usage records.** Each Task's `storagev1.UsageTask` carries its `Role` and `WorkID`. RepositoryMonitor Tasks record the role through `retainMonitorUsageTask` in `internal/controller/usage.go`: `review`, `repair`, `triage`, `research`, `plan` and `implement`. Each work request (`UsageWorkRequest`) names its monitor and repository.
- **A capacity queue.** The ACP dispatcher (`ACPDispatcher.dispatchScan` in `internal/controller/acp_dispatcher.go`) orders queued agent Tasks by `Task.spec.priority`, from 0 to 1000 with a default of 500. Priority ages by 25 every 30 seconds, and a Task is promoted after 5 minutes (`rankTaskForQueue` in `acp_task_queue.go`). A Task without runtime capacity waits in execution state `Queued`, under the `WaitingForCapacity` condition (`acp_waiting_for_capacity.go`).
- **No budget.** Nothing limits how many tokens a namespace, a monitor or a role may use in an hour, a day or a month. Nothing estimates a Task's cost before it starts, or stops a Task that runs far past it.

The gap showed up when a monitor lost its stored history. It re-reviewed every pull request in scope at once and exhausted a daily cap enforced outside Orka. Every later model call then failed. #1501 describes how review retries pile up in that state, a new Task about every 30 seconds per head.

An external cap is a good last line of defence, but it has limits:
- it can't tell a review from a repair, or one repository from another;
- it can't queue work, only refuse it.

To run many repositories around the clock inside a budget, Orka has to own that budget: admit work against it, queue what doesn't fit in a sensible order, and report how much has been used and why work is waiting.

## Decision

### 1. Resource model: a namespaced `TokenBudget`

Three options:

1. **Extend #159's routing-policy budget.** #159's budget is a conserved allowance that a coordination subtree spends down: a parent grants to children, and the parent's reconciler is its sole writer. That's a different shape from a rolling window over a namespace's total consumption, which many unrelated Tasks share. Folding windows into it would give one object two accounting models.
2. **Reuse Kubernetes `ResourceQuota` with extended resources.** ResourceQuota counts declared requests on objects. It can't follow consumption reported after the fact, has no rolling windows, and Orka can't queue against it.
3. **A new namespaced `TokenBudget`.**

Option 3 is chosen. `TokenBudget` is a windowed quota on consumption, in the spirit of ResourceQuota.

Budgets are opt-in per namespace, like ResourceQuota:
- A namespace with no `TokenBudget` stays unlimited and takes today's paths unchanged.
- A Task must fit every budget that selects it.

Phase 1 shape:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: TokenBudget
metadata:
  name: monitors
  namespace: team-a
spec:
  selector:                       # all fields optional; empty selects every agent Task in the namespace
    monitors: [orka]              # RepositoryMonitor names
    repositories: [owner/repo]    # orka.ai/github-repository label values
    agents: [reviewer]            # Agent names
    roles: [review, repair]       # see section 2
  limits:
    - window: Day                 # Hour | Day | Month
      totalTokens: 40000000       # input + cached input + cache write + output
      outputTokens: 4000000
  estimates:
    default: 500000               # required; used until a role has enough history
    roles:
      review: 600000
  drainOrder: [interactive, review, repair, triage, research, plan, implement]   # optional
  interactiveHeadroomPercent: 10  # share of each window only interactive Tasks may use
status:
  windows: [...]                  # used, reserved and limit per window and unit
  queuedTasks: 3
  estimates: [...]                # per monitor and role p90 (section 5)
  conditions: [...]               # Exhausted, UsageUnknown
```

### 2. Scopes

A `TokenBudget` selects Tasks by namespace (its own), monitor, repository, Agent and role. Several budgets may select the same Task, and the Task must fit all of them, as with overlapping ResourceQuotas.

Roles are fixed values: `interactive`, `review`, `repair`, `triage`, `research`, `plan`, `implement` and `advisor`.
- The monitor already records the first six on `UsageTask.Role`. It also sets them as a new label, `orka.ai/budget-role`, so admission can match a Task before any usage exists.
- A Task without the label is `interactive`.
- `advisor` is the usage-record role from ADR 0073. It's charged to the Task that consulted, and it can be limited separately.

Labels sit inside the namespace's trust boundary, as ResourceQuota's priority-class scopes do. A namespace member who mislabels a Task moves it between their own budgets, but can't escape a namespace-wide budget.

### 3. Units

**Phase 1 counts tokens.** Each limit can bound any of `totalTokens`, `inputTokens`, `cachedInputTokens` and `outputTokens`. Cache writes count as input in `totalTokens` and `inputTokens`, because providers bill them as input. Tokens always work: every runtime reports them, and they need no price table.

**Money limits come in phase 2, after #159. In phase 1 the field doesn't exist in the API at all.** It isn't added as a field that is always rejected, for two reasons:
- Adding an optional field later is a compatible change for every existing object.
- A field the API accepts but refuses would fix the money unit and its name before #159 has settled the catalog it depends on.

The phase 2 design:
- A limit gains an optional `microUSD` bound.
- Money is derived from the usage records' tokens and the price in #159's cluster-scoped `ModelCatalog`, matched on the Provider name and the model the usage record reports. Each catalog entry carries micro-USD per million tokens for input, cached input, cache write and output, as #159 proposes.
- A zero price is valid. It makes money limits inert for that model, while token limits still apply.
- A model with no catalog entry has an unknown price. A budget with a `microUSD` limit then treats that Task's spend as unknown and fails closed (section 8). Token-only budgets are unaffected.

### 4. Windows: rolling Hour, Day and Month

Windows are rolling: 1 hour, 24 hours and 30 days, measured back from now over each usage record's `ObservedAt`.

Calendar windows were rejected. Every queued Task would become admissible at the same instant when the window resets, and that recreates the burst that budgets exist to prevent. In a rolling window, capacity comes back gradually as old usage ages out.

### 5. Enforcement points

1. **Admission reserves an estimate.** *(Phase 1.)*
   - **Where:** before the ACP dispatcher reserves a RuntimePool slot (`dispatchScan`, ahead of `reserveTask`), and before `TaskReconciler.createTaskJob` creates a native AI worker Job.
   - **What it checks:** that, in every selected budget and window, `used + reserved + estimate <= limit`.
   - **The estimate:**
     - the p90 of completed Tasks' total tokens over the last 7 days, per monitor and role, once there are at least 20 samples;
     - otherwise `spec.estimates.roles[role]`;
     - otherwise `spec.estimates.default`.

     The budget's status controller computes the p90s and publishes them in `status.estimates`.
   - **The reservation:** recorded on the Task as `status.budget`: the reserved tokens, the budget names and the time. Until the Task settles, a budget counts `max(reserved, observed)` for it.
2. **Dispatch queues what doesn't fit.** *(Phase 1.)*
   - The Task stays `Pending` with execution state `Queued`. Its execution reason becomes `BudgetExhausted` (or `BudgetUsageUnknown`). The existing `WaitingForCapacity` condition gets a matching new reason and a message naming the budget and window.
   - The Task isn't failed or retried, and holds no runtime slot.
   - The monitor also stops creating new Tasks in a scope whose budget is exhausted. It skips the item with reason `budget_exhausted` (in `repositoryMonitorPullRequestSkipReason`) and sets a monitor condition. A full window therefore doesn't fill etcd with queued Tasks.
3. **A hard per-Task ceiling.** *(Phase 2, after #159.)*
   - **The ceiling:** a budget gains `perTask.maxTotalTokens`, and each Task's ceiling is the smallest value among its budgets and #159's subtree allowance.
   - **ACP Tasks:**
     - The dispatcher already receives the attempt's `UsageUpdate` events on the prompt stream.
     - When cumulative usage reaches the ceiling, it cancels the prompt through the existing `requestACPPromptCancellation` path. That path ends the turn at a model-call boundary and settles the attempt normally.
     - The wire reason is `task_timeout`. A token ceiling is a controller-owned limit just like a deadline, so the harness protocol and runtime images don't change.
     - The Task's execution ends `Failed` with the new execution reason `TokenLimitExceeded`.
   - **Native AI Tasks:** the worker receives its ceiling as `ORKA_TOKEN_ALLOWANCE` and stops before a model call that would start past it. This is the worker meter #159 describes.
   - **Stop, don't park:** a Task at its ceiling stops as `TokenLimitExceeded`. A data-only park until the window rolls (ADR 0041) is left to a later record, because a parked turn still holds its Session and gives no bound on when it resumes.
4. **Nothing is preempted.** A running Task is never stopped to make room for another, whatever its priority. A window that fills up mid-Task doesn't stop the Task either. The Task's usage is counted against the window. In phase 2, the Task's own ceiling bounds the overshoot.

### 6. Priority and fair share

When a budget has more queued work than room, its queue drains in this order:

1. **Role class first.** The default order is `interactive`, then `review`, then `repair`, then `triage`, `research` and `plan`, then `implement`. A budget may set its own order in `spec.drainOrder`.
   - Reviews come before repairs because a review produces the verdict that every later step needs.
   - Interactive work comes first because a person is waiting.
   - `interactiveHeadroomPercent` keeps part of each window for interactive Tasks, so a busy set of monitors can't lock out a person.
2. **Task priority, within a role class only**, with the existing aging (`rankTaskForQueue`). This keeps today's runtime-capacity behaviour inside a class, but it never moves a Task ahead of a higher class.
3. **Fair share across monitors and repositories.** Among Tasks that are equal on the first two keys, the one whose monitor and repository has used the least of the window goes first. One busy repository then can't take a shared budget from the others.

There is no backfill. If the head of a budget's queue doesn't fit, lower-ordered Tasks in that budget wait too, even if they're smaller; otherwise a stream of small Tasks would starve a large review. Tasks in other budgets are unaffected.

When the window rolls and room returns, the dispatcher admits Tasks in this order on its next scan. It also requeues itself for the time the oldest charge in an exhausted window ages out, so queued work doesn't wait for an unrelated event.

### 7. Multi-replica correctness

- **Admission is a single writer.**
  - It runs only in the leader: the ACP dispatcher is already `NeedLeaderElection`, and the TaskReconciler runs under the leader's manager.
  - Both admission paths share one in-process admitter, which holds the reservation ledger under a mutex.
  - A new leader rebuilds that ledger from non-terminal Tasks' `status.budget` before it admits anything.
  - Writes to `status.budget` use the Task's resource version, so a stale leader's reservation fails instead of being double-counted.
- **Consumption comes from the usage store.**
  - A new optional storage family, `usage.window.v1`, sums usage records by window and scope in one query.
  - It's announced in `ProviderInfo.Capabilities`, following ADR 0067, so it needs no `ContractRevision` change.
  - SQLite implements it, and `storagetest` gets a conformance file for it.
- **Without the family,** the controller reads the store through `LoadUsage` with `MaxRecords`. If that result is truncated, the total is unknown (section 8).
- **External adapters:** the storage wire carries usage records, but it has no Usage service yet (`usage.proto`). Budgets on an external adapter stay `UsageUnknown` until a Usage service lands, and the wire RPC comes with that service.

### 8. Visibility and safety

- **Status:**
  - `TokenBudget.status` reports used and reserved tokens per window and unit, the queued Task count, the estimates, and the conditions `Exhausted` and `UsageUnknown`.
  - Each Task gets `status.budget` and the `WaitingForCapacity` reason.
  - Each RepositoryMonitor gets a `BudgetExhausted` condition.
- **Events** on the `TokenBudget` when a window becomes exhausted and when it recovers.
- **Metrics:**
  - `orka_token_budget_used_tokens` and `orka_token_budget_limit_tokens`, by budget, window and unit;
  - `orka_token_budget_queued_tasks`;
  - `WaitingForCapacity` entries through the existing `metrics.RecordWaitingForCapacity`, with the new reason.
- **Fail closed when usage is unknown.**
  - If the store can't answer, or its answer is truncated, the budget is `UsageUnknown` and admits nothing new. Running Tasks continue.
  - A Task whose usage was never reported is charged its full reservation, not zero. The usage report already marks such attempts as `unreported`.
- **Defence in depth with an external breaker.**
  - An operator who also caps spend at the provider should set Orka's budgets below that cap, so Orka queues work before the provider refuses it.
  - The provider cap stays the backstop for anything Orka can't see.
  - A provider refusal is a failed model call and is charged whatever usage it reported. #1501's backoff, not this record, decides when the failed work is tried again.

### 9. Retry storms

- **Every attempt is charged.** Every dispatch reserves and every model call is recorded, whatever the Task's outcome, so retries use up the budget like any other work. A storm exhausts its scope's budget and then queues, instead of reaching the provider.
- **The monitor stops at the source.** Once a budget is exhausted, the monitor stops creating Tasks in that scope (section 5.2).
- **#1501 bounds each head.** It backs off repeated failures on one head exponentially, with a cap, and marks the item for a person after repeated failures. #1501 slows each item, and this record bounds the total. Neither depends on the other landing first.

## Consequences

- One Orka can run many repositories inside a fixed token budget, with work queuing in a predictable order rather than failing at a provider limit.
- A budget is only as accurate as the usage the runtimes report. Unreported usage is charged at its reservation, which can keep work queued longer than strictly needed.
- The first Task of a role in a monitor with no history is admitted on the configured estimate. That's conservative on purpose.
- Until phase 2, a single Task can run past its estimate. Its usage still counts against the window, so later work queues, but the Task itself isn't stopped.
- New surfaces to maintain in phase 1:
  - one CRD;
  - a Task status field and a label;
  - two condition reasons and two execution reasons;
  - an optional storage family.

  Phase 2 adds the `microUSD` bound, the price part of #159's `ModelCatalog`, `perTask.maxTotalTokens`, an execution reason and a worker environment variable.
- External storage adapters can't enforce budgets until a Usage service exists on the wire. Until then their budgets report `UsageUnknown` and fail closed.
- Out of scope:
  - #159's routing, subtree allowances and escalation;
  - preemption;
  - per-provider rate limits and 429 cooldowns;
  - a data-only park on exhaustion.
