# 79. Token budgets as a schedulable resource

Date: 2026-12-04

## Status

Proposed. This record makes model tokens a namespaced resource that Orka admits, queues and reports, in the way Kubernetes treats CPU and memory with ResourceQuota and Pod priority. It is opt-in: an installation with no `TokenBudget` behaves exactly as before.

It lands in two phases:
- **Phase 1:** token quotas, admission, queueing and visibility. Phase 1 adds no storage wire and no `ContractRevision` change.
- **Phase 2, after #159:** money limits priced from #159's `ModelCatalog`, and a hard per-Task ceiling.

This record builds on #159 and doesn't replace it. #159's Model Router proposes a `ModelCatalog` with prices and a conserved, per-subtree monetary ledger. This record adds a windowed quota over aggregate consumption. #159's routing, subtree allowances and outcome-based escalation stay with #159.

What it amends is listed under "Impact on existing installations".

## Context

Orka records model usage but never acts on it.

What exists today:
- **Usage records.** Every model call or ACP attempt becomes a `storagev1.UsageObservation` with input, output, cached-input and cache-write tokens, a provider and a model (`pkg/storage/v1/usage.go`). Each Task's `storagev1.UsageTask` carries its `Role` and `WorkID`, and RepositoryMonitor Tasks record their role through `retainMonitorUsageTask` (`internal/controller/usage.go`). `UsageStore.LoadUsage` reads a namespace's records for a time range, bounded by `UsageFilter.MaxRecords`, and returns `ErrUsageSelectionTooLarge` when the selection is larger. `internal/usage/report.go` turns those records into per-Task totals.
- **A capacity queue for ACP Tasks.** The ACP dispatcher (`ACPDispatcher.dispatchScan` in `internal/controller/acp_dispatcher.go`) orders queued agent Tasks with `sortACPTasksByQueuePriority`. `rankTaskForQueue` and `taskQueueRankLess` (`acp_task_queue.go`) age `Task.spec.priority` by 25 every 30 seconds and promote a Task that has waited 5 minutes ahead of every unpromoted one, oldest first. `reserveTask` then claims RuntimePool capacity (`claimRuntimePoolReservation`) and releases the claim if a later step fails. A Task without runtime capacity stays in execution state `Queued` under the `WaitingForCapacity` condition (`acp_waiting_for_capacity.go`).
- **A slot limit for every Task.** With `--max-tasks-per-namespace`, `TaskReconciler.acquireNamespaceAdmission` takes a namespace slot before either path runs. Native AI Tasks then go to `TaskReconciler.createTaskJob`. They have no execution status and no `WaitingForCapacity` condition: a native Task that waits stays in phase `Pending`, and the only trace is an event.
- **Controller epochs.** The dispatcher acts only under the current controller epoch (`ControllerEpochManager.CurrentFence`) and leaves Tasks from older epochs to stale recovery (ADR 0064, line 36). Storage record writes are epoch-fenced the same way (ADR 0067, line 199).
- **No budget.** Nothing limits how many tokens a namespace or a kind of work may use in an hour, a day or a month.

The gap shows when work arrives in a burst. A monitor that loses its stored history, for example, re-reviews every pull request in scope at once, and if spend is capped only at the provider, every model call fails once that cap is reached. #1501 describes how review retries pile up in that state.

An external cap is a good last line of defence, but it can't tell a review from a repair, and it can't queue work, only refuse it. To run many repositories inside a budget, Orka has to admit work against that budget, queue what doesn't fit, and report how much has been used and why work is waiting.

## Decision

### 1. Resource model: a namespaced `TokenBudget`

Three options:

1. **Extend #159's routing-policy budget.** #159's budget is a conserved allowance that a coordination subtree spends down, with the parent's reconciler as its sole writer. A rolling window over a namespace's consumption, shared by unrelated Tasks, is a different shape. Folding it in would give one object two accounting models.
2. **Reuse Kubernetes `ResourceQuota` with extended resources.** ResourceQuota counts declared requests. It can't follow consumption reported after the fact, has no rolling windows, and Orka can't queue against it.
3. **A new namespaced `TokenBudget`.**

Option 3 is chosen. Budgets are opt-in per namespace, like ResourceQuota. A namespace with no `TokenBudget` takes today's paths unchanged, and a Task must fit every budget that selects it.

Phase 1 shape:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: TokenBudget
metadata:
  name: monitors
  namespace: team-a
spec:
  selector:                         # a label selector over Tasks; empty selects every type: agent and type: ai Task
    matchLabels:
      orka.ai/repository-monitor: orka
  limits:
    - window: Day                   # Hour | Day | Month
      totalTokens: 40000000         # input + cached input + cache write + output
      outputTokens: 4000000
  estimates:
    default: 500000                 # required
    overrides:                      # optional; first match wins
      - selector:
          matchLabels:
            orka.ai/monitor-role: review
        totalTokens: 600000
  headroom:                         # optional
    selector:
      matchExpressions:
        - key: orka.ai/repository-monitor
          operator: DoesNotExist
    percent: 10
  drainOrder:                       # optional; honoured only with --token-budget-drain-order
    labelKey: orka.ai/monitor-role
    values: [review, repair, triage, research, plan, implement]
    maxWait: 1h
status:
  windows: [...]                    # used, reserved and limit per window and unit
  queuedTasks: 3
  drainOrderActive: false
  conditions: [...]                 # Exhausted, UsageUnknown
```

### 2. Selection

A `TokenBudget` selects Tasks in its own namespace with `spec.selector`, a standard `metav1.LabelSelector`. Several budgets may select one Task, and the Task must fit all of them, as with overlapping ResourceQuotas. The CRD names no monitor kinds, roles or other values: what a budget covers, how it estimates and how it drains are all expressed with labels.

The labels a budget can use today include `orka.ai/repository-monitor` and `orka.ai/github-repository`, which monitors already set. Monitors also start setting `orka.ai/monitor-role` on the Tasks they create, with the same value they already record as the usage role (`review`, `repair`, `triage`, `research`, `plan` or `implement`), so a budget can tell those Tasks apart before any usage exists. Nothing in the core reads that label: it is one label key a budget may select or drain by.

A budget's labels are like any label a namespace member can set: they sit inside the namespace's trust boundary. A namespace member who relabels a Task moves it between their own budgets, but can't escape a budget with an empty selector. A Task's budget membership is frozen when it is admitted (section 5), so relabelling a running or finished Task changes nothing.

### 3. Units

Phase 1 counts tokens. Each limit can bound any of `totalTokens`, `inputTokens`, `cachedInputTokens` and `outputTokens`. Cache writes count as input in `totalTokens` and `inputTokens`, because providers bill them as input. Every runtime reports tokens, and they need no price table.

Money limits come in phase 2, with #159. In phase 1 the field doesn't exist in the API, so the money unit isn't fixed before #159 settles the catalog it depends on, and adding the optional field later is a compatible change.

### 4. Windows

Windows are rolling: 1 hour, 24 hours and 30 days, measured back from now over each usage record's `ObservedAt`. Calendar windows were rejected because every queued Task would become admissible at the reset, which recreates the burst budgets exist to prevent.

### 5. Admission

**Estimates.** A Task's estimate is a number of total tokens: the `totalTokens` of the first `spec.estimates.overrides` entry whose selector matches it, or else `spec.estimates.default`. Estimates learned from history are left to a later record.

**The check.** In every budget that selects the Task and every window:
- **`totalTokens` limits** take the estimate: the Task fits when `used + reserved + estimate <= limit`. Reservations are counted in total tokens, so only these limits are charged ahead of use.
- **`inputTokens`, `cachedInputTokens` and `outputTokens` limits** take no estimate: the Task fits while `used < limit`, where `used` includes what running Tasks have already reported. A Task can overshoot one of these limits by what it uses itself, which phase 2's ceiling bounds.
- **Headroom.** A Task that doesn't match `spec.headroom.selector` may use only `limit × (100 − headroom.percent) / 100` of each limit; a Task that matches may use the whole limit.

**Clamping.** An estimate larger than the room a Task may use is clamped to it: to the smallest `totalTokens` limit for a Task that matches the headroom selector, and to that limit less the headroom share for one that doesn't. Every Task can therefore fit once the window is empty.

**Reserve after the capacity claim.** The budget reservation is the last claim before a Task starts, and it is undone whenever the start doesn't happen:
- **ACP Tasks:** in `reserveTask`, after `claimRuntimePoolReservation` succeeds. If the Task doesn't fit, the dispatcher releases the pool claim through the existing `releaseClaim` path. If a later step in `reserveTask` fails, the dispatcher releases both the pool claim and the budget reservation. A Task bound to an external `runtimeRef` has no pool claim, so its budget reservation is its first claim and is released the same way.
- **Native AI Tasks:** in `createTaskJob`, after `acquireNamespaceAdmission` has taken any namespace slot and before the Job is created. If the Task doesn't fit, the reconciler releases its namespace slot (`releaseTaskAdmissionSlot`) and requeues it. If Job creation fails, it releases the budget reservation.

A Task waiting for a budget therefore holds no runtime slot and no namespace slot.

**The reservation record.** The reservation is recorded on the Task as `status.budget`: the reserved tokens, the budgets that selected it, the controller epoch and the time. Task status is a Kubernetes control record (ADR 0067, line 225), so phase 1 keeps reservations there and writes nothing new to the storage provider. Until the Task settles, a budget charges it `max(reserved, observed)`; afterwards it charges what was observed.

**Queued states.** A Task that doesn't fit isn't failed or retried:
- **ACP Tasks** stay in execution state `Queued`, with execution reason `BudgetExhausted` or `BudgetUsageUnknown`.
- **Native AI Tasks** have no execution status, so they get their own queued state: they stay in phase `Pending`, no Job is created, and the reconciler requeues them.
- **Both** get a new Task condition, `WaitingForTokenBudget`, which is `True` with reason `BudgetExhausted` or `BudgetUsageUnknown` and a message naming the budget, window and unit, and turns `False` with reason `Admitted` once the Task is reserved. The `WaitingForCapacity` condition and its reasons don't change.

**Nothing is preempted.** A running Task is never stopped to make room for another. A window that fills up mid-Task doesn't stop it; its usage counts against the window. In phase 2 a per-Task ceiling bounds that overshoot.

### 6. Drain order

When a budget has more queued Tasks than room, it admits only the head of its own queue. There is no backfill: if the head doesn't fit in this budget, smaller Tasks behind it in this budget wait too, so a stream of small Tasks can't starve a large one. Only a head that this budget refuses holds this budget's queue. A head that fits here but waits for another budget, or for runtime capacity, doesn't hold back the Tasks behind it in this budget. Tasks that no exhausted budget selects are unaffected.

**Default order.** By default a budget's queue uses today's queue order, `rankTaskForQueue` and `taskQueueRankLess`: aged priority, the 5-minute promotion, then queue time. Without the flag below, budgets change when queued Tasks run, never in what order. That ordering moves, unchanged, into a small package with no controller dependencies, so the dispatcher and the budget evaluator share one implementation.

**Label-based order, behind a flag.** With the controller flag `--token-budget-drain-order` (default off), a budget's `spec.drainOrder` sorts its queue by the position of the Task's `drainOrder.labelKey` value in `drainOrder.values`. A Task without the label, or with a value not in the list, drains after every listed value. Within one value, the default order applies. The values are free-form: the CRD gives no meaning to any of them. Without the flag, `spec.drainOrder` is accepted and ignored, and `status.drainOrderActive` reports `false`.

**Interaction with the 5-minute promotion.** A Task waiting for a budget window routinely waits more than 5 minutes. If the promotion applied across labels, every waiting Task would be promoted and a budget's queue would become first-in, first-out, so label order would decide nothing just when it matters. Inside a budget's queue, label order therefore comes before the 5-minute promotion. That would let a steady stream of higher-ordered Tasks starve a lower-ordered one, so the starvation bound moves to the budget: a Task that has waited longer than `drainOrder.maxWait` (default 1 hour, from 5 minutes to 24 hours) is promoted ahead of label order, oldest first. The runtime-capacity order across all queued Tasks in `dispatchScan` is unchanged, including its 5-minute promotion.

**Headroom.** `spec.headroom` keeps a share of each window for Tasks its selector matches, for example Tasks a person starts rather than a monitor, so a busy set of monitors can't lock people out.

When room returns, the dispatcher admits Tasks in this order on its next scan. It also requeues itself for when the oldest charge in an exhausted window ages out, so queued work doesn't wait for an unrelated event. The native path requeues for the same time.

### 7. Multi-replica correctness and fencing

- **One admitter, in the leader.** The ACP dispatcher is a leader-elected runnable (ADR 0064, line 33), and the TaskReconciler runs under the leader's manager. Both paths share one in-process admitter that holds the reservation ledger under a mutex.
- **Reservations are fenced by the controller epoch and written with a status resourceVersion check.** The admitter takes `CurrentFence` immediately before it writes `status.budget` and records `fence.Epoch` there. The write itself is a status update conditioned on the Task's resourceVersion, the compare-and-swap token ADR 0067 (line 225) names for every Kubernetes control-record transition, so a concurrent change to the Task makes the write fail and the admitter tries again on its next scan. The epoch decides whether a reservation counts; the resourceVersion keeps the write atomic. An ACP Task is reserved only while its `status.execution.controllerEpoch` equals the fence, the same check `reserveTask` already makes. A reservation counts while its epoch is current, or once its Task has started, because then the work is real whichever leader admitted it. A reservation from an older epoch on a Task that never started is void: the Task is admitted again under the new epoch. This follows the dispatcher's rule that work from an older epoch is outside admission (ADR 0064, line 36) and the storage rule that writes commit only under the current epoch (ADR 0067, line 199).
- **A new leader rebuilds the ledger** from the non-terminal Tasks' `status.budget` before it admits anything, voiding stale reservations as above.
- **The CRDs must be current.** At startup the admitter discovers whether the `TokenBudget` API is served. If it isn't, the admitter treats every namespace as having no budget and takes today's paths. If a written `status.budget` doesn't read back, for example because a stale `Task` CRD pruned it, every namespace with a budget is `UsageUnknown` and admits nothing new until the CRD is updated.

### 8. Usage source: existing reads, no new storage wire

Phase 1 reads consumption only through what the storage contract already has:
- For each namespace that has a `TokenBudget`, the admitter calls `LoadUsage` for that namespace over the longest window in use, with a fixed `MaxRecords`, and builds per-Task totals with `internal/usage`. It reuses the result for at most 30 seconds, not once per Task.
- **Attribution to budgets:**
  - A Task that still exists and has `status.budget` is charged to the budgets recorded there.
  - A Task that still exists but was never admitted against a budget, such as one that ran before the budget was created, is charged to the budgets whose selectors match its current labels.
  - Usage whose Task no longer exists can't be matched to a selector, so it is charged to every budget in the namespace. Deleting Tasks can therefore only make a budget stricter, never looser.
- **Unknown usage fails closed.** If `LoadUsage` fails or returns `ErrUsageSelectionTooLarge`, every budget in that namespace is `UsageUnknown` and admits nothing new. Running Tasks continue. Usage that a runtime never reported is charged at the Task's reservation, not zero.
- **Storage contract.** Phase 1 adds no method, family or wire RPC, and doesn't change `ContractRevision`. The in-tree SQLite provider already serves `LoadUsage`. Out-of-tree adapters get it over the wire with the Usage service in #1458; until an adapter serves it, budgets on that adapter report `UsageUnknown` and fail closed.
- **Known limit.** A namespace whose Month window holds more records than the read allows stays `UsageUnknown` until its usage falls below the limit. Such namespaces should use Hour and Day windows in phase 1. If phase 2 needs a summed window read, it becomes an optional family behind a capability in `ProviderInfo.Capabilities` (ADR 0067, lines 649 and 757), with no `ContractRevision` change, which first needs the storage stack in #512 to support optional wire families.

### 9. Visibility

- **Status:** `TokenBudget.status` reports used and reserved tokens per window and unit, the queued Task count, whether the drain order is active, and the conditions `Exhausted` and `UsageUnknown`. Each Task gets `status.budget` and the `WaitingForTokenBudget` condition.
- **Events** on the `TokenBudget` when a window becomes exhausted and when it recovers.
- **Metrics:** `orka_token_budget_used_tokens` and `orka_token_budget_limit_tokens` by budget, window and unit, and `orka_token_budget_queued_tasks`.
- **An external breaker stays the backstop.** An operator who also caps spend at the provider should set Orka's budgets below that cap, so Orka queues work before the provider refuses it. A provider refusal is a failed model call, charged whatever usage it reported; #1501's backoff decides when that work is tried again.

### 10. Retry storms

- Every dispatch reserves and every model call is recorded, whatever the outcome, so retries spend a budget like any other work. A storm exhausts its budget and then queues instead of reaching the provider.
- A monitor checks, before it creates a Task, whether a budget that would select that Task (by the labels the monitor is about to set) is `Exhausted` or `UsageUnknown`. If one is, it skips the item with reason `budget_exhausted` and sets a `BudgetExhausted` condition, so a full window doesn't fill the cluster with queued Tasks. It tries again on a later run.
- #1501 backs off repeated failures on one head. #1501 slows each item and this record bounds the total; neither depends on the other.

### 11. Phase 2, after #159

- A limit gains an optional `microUSD` bound, priced from #159's `ModelCatalog` by provider and model. A zero price is valid. A model with no price makes a money-limited budget `UsageUnknown`; token-only budgets are unaffected.
- A budget gains `perTask.maxTotalTokens`. The ACP dispatcher cancels a prompt that reaches its ceiling through the existing `requestACPPromptCancellation` path with the `task_timeout` reason, and the Task ends `Failed` with reason `TokenLimitExceeded`. A token ceiling reuses `task_timeout` on the wire because both are controller-owned limits that end the turn the same way, and a new cancel reason would change the harness protocol and every runtime image. The controller keeps the two apart in the Task's execution reason. The native worker stops before a model call past its allowance, which is #159's worker meter. A Task at its ceiling stops; it isn't parked.
- If phase 1's reads prove too slow or too small, a summed window read arrives as the optional family described in section 8.

## Impact on existing installations

- **No `TokenBudget`, no change.** The dispatcher, the native Job path, queue order, conditions and metrics behave exactly as today. The admitter does nothing and reads no usage for a namespace without a budget, and an installation whose cluster doesn't serve the `TokenBudget` API is treated as having no budgets. Two things are visible without a budget: the `TokenBudget` CRD is installed, and Tasks that monitors create carry the new `orka.ai/monitor-role` label.
- **Upgrading.** Helm doesn't update CRDs, so apply the new `TokenBudget` CRD and the updated `Task` CRD (for `status.budget`) from the target chart before upgrading the controller, as `charts/orka/README.md` describes. A missing `TokenBudget` CRD means no budgets; a stale `Task` CRD fails closed for namespaces that have budgets (section 7).
- **Creating a budget** affects only the Tasks it selects. Running Tasks continue. Queued Tasks are admitted against it from the next scan, and existing usage in the window counts at once.
- **Label-based drain order** is off until the operator sets `--token-budget-drain-order`. Without the flag, a budget's queue keeps today's order.

What this record amends:
- **ADR 0048** left dispatch unchanged. This record changes when dispatch happens, only for Tasks a `TokenBudget` selects, and changes dispatch order only for those Tasks and only behind `--token-budget-drain-order`.
- **The queue order in `acp_task_queue.go`.** Inside a budget's queue with label order active, label order comes before the 5-minute promotion, and `drainOrder.maxWait` is the starvation bound instead (section 6). The order across all queued Tasks is unchanged. No recorded decision covers the promotion, so none is superseded.
- **ADR 0064, line 33.** The leader-elected dispatcher gains one more admission step, inside the same runnable. The entry stands as recorded.
- **ADR 0067, line 225** stands as recorded: `status.budget` writes use the status resourceVersion as their compare-and-swap token, with the controller epoch as an additional fence.
- **The storage contract (ADR 0067)** is unchanged: no new obligation, no capability and no wire, so line 757 needs no revision bump.

## Consequences

- One Orka can run many repositories inside a fixed token budget, with work queuing in a predictable order rather than failing at a provider limit.
- A budget is only as accurate as the usage runtimes report. Unreported usage is charged at its reservation, and usage of deleted Tasks is charged to every budget in its namespace, both of which can keep work queued longer than strictly needed.
- Configured estimates can be wrong. Too high delays work; too low lets a Task overshoot, which the window then absorbs. Phase 2's ceiling bounds the overshoot.
- Busy namespaces may hit the read limit for Month windows in phase 1 and fail closed.
- New surfaces in phase 1: one CRD, a Task status field and condition, two execution reasons, a monitor label and condition, and a controller flag.
- Out of scope: #159's routing, subtree allowances and escalation; preemption; fair share between monitors or repositories; per-provider rate limits; parking a Task when its window fills.
