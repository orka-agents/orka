# 79. Token budgets as a schedulable resource

Date: 2026-12-07

## Status

Proposed. This record makes model tokens a namespaced resource that Orka admits, queues and reports, in the way Kubernetes treats CPU and memory with ResourceQuota and Pod priority. It is opt-in: an installation with no `TokenBudget` behaves exactly as before.

It lands in two phases:
- **Phase 1:** token quotas over rolling windows, admission, queueing and visibility. Phase 1 changes neither the storage contract nor the Task CRD. It measures what ACP Tasks really consume only once #1221 lands; until then it charges their estimates (section 8).
- **Phase 2, after #159:** money limits priced from #159's `ModelCatalog` (#541), and a hard per-Task ceiling.

This record builds on #159 and doesn't replace it. #159's Model Router proposes a `ModelCatalog` with prices and a conserved, per-subtree monetary ledger. This record adds a windowed quota over aggregate consumption. #159's routing, subtree allowances and outcome-based escalation stay with #159.

It supersedes no recorded decision. What it amends is listed under "Impact on existing installations", and the questions it leaves open are listed at the end.

## Context

Orka records model usage but never acts on it.

What exists today:
- **Usage records.** Every model call or ACP attempt becomes a `storagev1.UsageObservation` (`pkg/storage/v1/usage.go`). An observation is a snapshot of a cumulative counter, not an event, and its input count already includes cache reads and cache writes (ADR 0067, "Usage observations are cumulative counter snapshots"). `usage.TaskTokens` turns the counters a Task touched into that Task's own share: a counter shared across a Session's turns contributes only this Task's increase (ADR 0063, "Task token attribution matches the report"). `ListTaskCounterObservations`, part of the mandatory state contract, returns the observations it needs (ADR 0067, "Shared counters need other Tasks' observations"). A monitor Task's `storagev1.UsageTask` also carries its `Role` and `WorkID`, and the usage report already computes tokens per merged pull request.
- **What is metered.** Native AI workers report each model call's tokens. Built-in ACP runtimes report none yet: the supervisor parses the agent's prompt usage but never puts it on the completed event, and it maps mid-prompt `usage_update` notifications to context-window occupancy only (#1221).
- **A capacity queue for ACP Tasks.** The ACP dispatcher (`ACPDispatcher.dispatchScan`) orders queued agent Tasks with `sortACPTasksByQueuePriority`. `rankTaskForQueue` and `taskQueueRankLess` (`acp_task_queue.go`) age `Task.spec.priority` by 25 every 30 seconds and promote a Task that has waited 5 minutes ahead of every unpromoted one, oldest first. `reserveTask` then claims RuntimePool capacity (`claimRuntimePoolReservation`), moves the durable prompt attempt to `Reserved` under the controller epoch, and releases the claim if a later step fails. A Task without runtime capacity stays in execution state `Queued` under the `WaitingForCapacity` condition, which ADR 0069 ("Capacity waits are retryable and bounded by the Task deadline") keeps for runtime and provider capacity. An ACP Task's deadline runs from its creation, so time spent queued counts against `spec.timeout` (`acpTaskDeadline`).
- **A slot limit for every Task.** With `--max-tasks-per-namespace`, `TaskReconciler.acquireNamespaceAdmission` takes a namespace slot before either path runs. The grants live in a Lease in the controller namespace, written after an uncached read with a resourceVersion check (`task_admission_slots.go`), and an admission policy lets only the controller write it (ADR 0063, "Task admission ledgers are controller-only"). Native AI Tasks then go to `TaskReconciler.createTaskJob`. They have no execution status and no `WaitingForCapacity` condition: a native Task that waits stays in phase `Pending`, and the only trace is an event.
- **Controller epochs.** The dispatcher acts only under the current controller epoch (`ControllerEpochManager.CurrentFence`) and leaves Tasks from older epochs to stale recovery (ADR 0064, "Stale-epoch recovery runs outside dispatch slots").
- **No budget.** Nothing limits how many tokens a namespace, a monitor or a kind of work may use in an hour, a day or a month.

The gap shows whenever work fails, loops or arrives in a burst:
- **Retries without backoff.** A failed review Task is recreated on the next inventory run, about every 30 seconds while a workflow is managed. #1501 counted 16 review Tasks in 12 minutes for one monitor while the provider refused requests, and #1546 one pull request with 14 failed reviews in 23 minutes while the provider was rate limiting.
- **Rate limits nobody retries.** On the direct Azure OpenAI route a 429 reaches Codex once and no layer retries it, so the prompt fails and its Task with it (#1454).
- **Work that rediscovers itself.** In one busy hour a monitor's Tasks each read about 660k tokens to write about 5k (#1546). Validation that fails because of its environment, not the change, sends heads round the review and repair loop again (#1492, #1513, #1519).
- **Bursts.** A monitor that loses its stored history re-reviews every pull request in scope at once.

If spend is capped only at the provider, every model call fails once that cap is reached. An external cap is a good last line of defence, but it can't tell a review from a repair, and it can't queue work, only refuse it. To run many repositories inside a budget, Orka has to admit work against that budget, queue what doesn't fit, and report how much has been used and why work is waiting. Each loop above has its own fix; a budget bounds what any loop, including one nobody has found yet, can spend in a window.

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
      totalTokens: 40000000         # input (cache reads and writes included) plus output
      outputTokens: 4000000
  estimates:
    default: 500000                 # required, in total tokens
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
  windows: [...]                    # per window and unit: limit, used, estimated, reserved
  queuedTasks: 3
  drainOrderActive: false
  conditions: [...]                 # Exhausted, UsageUnknown
```

### 2. Selection

A `TokenBudget` selects Tasks in its own namespace with `spec.selector`, a standard `metav1.LabelSelector`. It selects only `type: agent` and `type: ai` Tasks. Container Tasks make no model calls, so a repository validation Task, which is a container Task (`buildRepositoryValidationTask`), never waits for a budget, and neither does the review that is waiting for it. Several budgets may select one Task, and the Task must fit all of them, as with overlapping ResourceQuotas. The CRD names no monitor kinds, roles or other values: what a budget covers, how it estimates and how it drains are all expressed with labels.

Monitors already set `orka.ai/repository-monitor`, `orka.ai/github-repository` and `orka.ai/github-number` on the Tasks they create, so a budget can cover one monitor or one repository. Monitors write these values with `labels.SelectorValue`, and a selector must use the value as written: `owner/repo` isn't a valid label value, so the repository label holds an encoded form of it.

Monitors also start setting `orka.ai/monitor-role`, so a budget can tell a review from a repair before any usage exists. Its value is the action name that `RepositoryMonitorDesiredActionForActionKind` gives: `review`, `repair`, `triage`, `research`, `plan` or `implement`. That isn't always the value recorded as the Task's usage role: an issue action records its action kind, such as `issue_plan`, and that stays as it is. Nothing in the core reads the label. It is one label key a budget may select or drain by.

A budget's labels are like any label a namespace member can set: they sit inside the namespace's trust boundary. A namespace member who relabels a Task moves it between their own budgets, but can't escape a budget with an empty selector. A Task's budgets are recorded when it is admitted (section 7), so relabelling a running or finished Task changes nothing.

### 3. Units

Phase 1 counts tokens. A budget has at most one limit per window, and every limit sets `totalTokens`, so a burst is always charged ahead of use (section 5). `inputTokens` and `outputTokens` are optional extra bounds. Input includes cache reads and cache writes, as it does in the usage records, so `totalTokens` is input plus output, the same total the usage report shows. Cache reads and writes are breakdowns of input, not separate limits. Tokens need no price table.

Money limits come in phase 2, with #159. In phase 1 the field doesn't exist in the API, so the money unit isn't fixed before #159 settles the catalog it depends on, and adding the optional field later is a compatible change.

### 4. Windows

Windows are rolling: 1 hour, 24 hours and 30 days. Calendar windows were rejected because every queued Task would become admissible at the reset, which recreates the burst budgets exist to prevent.

A window is kept as a ledger of charges (section 7), not computed from usage records:
- **A Task counts in a window from the moment it is admitted until one window length after it settles.** While it runs, it is charged the larger of its reservation and the usage it has reported. When it settles, its final charge (section 8) is added to the ledger at the settlement time.
- **Settled charges are kept in time buckets:** one minute for the Hour window, fifteen minutes for Day and six hours for Month. A charge leaves a window at most one bucket late, never early. A long Task's usage therefore stays in a window somewhat longer than it would by the time each token was used, which errs towards queueing.
- **Why not sum usage records.** `LoadUsage` selects work and Tasks by when they started and returns the whole history of their counters. A sum over it would count consumption from before the window, would need a pre-window baseline for every cumulative counter, and would miss a long Task that started before the window. `usage.TaskTokens` already gets each Task's share right, including shared and cumulative counters, so the ledger only has to remember each Task's share and when it settled.

Because settled charges live in the ledger, deleting a Task, pruning old usage records or changing leaders loses no charge.

### 5. Admission

**Estimates.** A Task's estimate is a number of total tokens: the `totalTokens` of the first `spec.estimates.overrides` entry whose selector matches it, or else `spec.estimates.default`. Estimates learned from history are left to a later record. Status and metrics report each settled charge against its estimate (section 10), so estimates can be tuned from measurements first.

**The check.** In every budget that selects the Task and every window:
- **`totalTokens` limits** take the estimate: the Task fits when `used + reserved + estimate <= limit`. `used` is what settled Tasks were charged plus what running Tasks have reported, and `reserved` is the part of running Tasks' reservations that their reported usage doesn't yet cover. Reservations are counted in total tokens, so only these limits are charged ahead of use.
- **`inputTokens` and `outputTokens` limits** take no estimate: the Task fits while `used < limit`. A Task can overshoot one of these limits by what it uses itself, which phase 2's ceiling bounds.
- **Headroom.** A Task that doesn't match `spec.headroom.selector` may use only `limit × (100 − headroom.percent) / 100` of each limit; a Task that matches may use the whole limit.

**Clamping.** An estimate larger than the room a Task may use is clamped to it: to the smallest `totalTokens` limit for a Task that matches the headroom selector, and to that limit less the headroom share for one that doesn't. Every Task can therefore fit once the window is empty.

**Check first, reserve after the capacity claim.** The admitter checks for room before any capacity is claimed, so a Task that can't fit doesn't claim and release a runtime slot on every scan. It reserves last, and the reservation is undone whenever the start doesn't happen:
- **ACP Tasks:** in `reserveTask`, after `claimRuntimePoolReservation` succeeds and before the prompt attempt moves to `Reserved`. If the Task no longer fits, the dispatcher releases the pool claim through the existing `releaseClaim` path. If a later step in `reserveTask` fails, it releases both. A Task bound to an external `runtimeRef` has no pool claim, so its budget reservation is its first claim and is released the same way.
- **Native AI Tasks:** in `createTaskJob`, after `acquireNamespaceAdmission` has taken any namespace slot and before the Job is created. If the Task doesn't fit, the reconciler releases its namespace slot (`releaseTaskAdmissionSlot`) and requeues it. If Job creation fails, it releases the budget reservation.

A Task waiting for a budget therefore holds no runtime slot and no namespace slot. A Task is reserved once: a later attempt of the same Task, or a reservation step that is retried, finds the Task's open reservation and doesn't reserve again.

**Queued states.** A Task that doesn't fit isn't failed or retried:
- **ACP Tasks** stay in execution state `Queued`, with execution reason `BudgetExhausted` or `BudgetUsageUnknown`.
- **Native AI Tasks** have no execution status, so they get their own queued state: they stay in phase `Pending`, no Job is created, and the reconciler requeues them.
- **Both** get a new Task condition, `WaitingForTokenBudget`, which is `True` with reason `BudgetExhausted` or `BudgetUsageUnknown` and a message naming the budget, window and unit, and turns `False` with reason `Admitted` once the Task is reserved.

A budget is Orka's own policy, not capacity. Budget waits therefore don't use `WaitingForCapacity`, which ADR 0069 keeps for runtime and provider capacity, or the generic `AtCapacity` reason (ADR 0041), so a Task waiting for a budget can always be told apart from one waiting for a runtime. Like a capacity wait, a budget wait is bounded by the Task's deadline wherever its path enforces one before the Task starts: an ACP Task that reaches its deadline while waiting ends through the existing timeout-before-admission path, having never run.

**Nothing is preempted.** A running Task is never stopped to make room for another. A window that fills up mid-Task doesn't stop it; its usage counts against the window. In phase 2 a per-Task ceiling bounds that overshoot.

**Delegated children** are admitted like any Task their budgets select. A coordinator whose children can't fit waits for them until its own deadline. Until #159's subtree allowances let a parent reserve for its children, a coordinator's estimate is the place to account for them.

### 6. Drain order

When a budget has more queued Tasks than room, it admits only the head of its own queue: the Tasks it selects that are waiting to be admitted, on either path. There is no backfill: if the head doesn't fit in this budget, smaller Tasks behind it in this budget wait too, so a stream of small Tasks can't starve a large one. Only a head that this budget refuses holds this budget's queue. A head that fits here but waits for another budget, or for runtime capacity, doesn't hold back the Tasks behind it in this budget. Tasks that no exhausted budget selects are unaffected.

**Default order.** By default a budget's queue uses today's queue order, `rankTaskForQueue` and `taskQueueRankLess`: aged priority, the 5-minute promotion, then queue time. Without the flag below, budgets change when queued Tasks run, never in what order. That ordering moves, unchanged, into a small package with no controller dependencies, so the dispatcher and the budget evaluator share one implementation.

**Label-based order, behind a flag.** With the controller flag `--token-budget-drain-order` (default off), a budget's `spec.drainOrder` sorts its queue by the position of the Task's `drainOrder.labelKey` value in `drainOrder.values`. A Task without the label, or with a value not in the list, drains after every listed value. Within one value, the default order applies. The values are free-form: the CRD gives no meaning to any of them. Without the flag, `spec.drainOrder` is accepted and ignored, and `status.drainOrderActive` reports `false`.

**Interaction with the 5-minute promotion.** A Task waiting for a budget window routinely waits more than 5 minutes. If the promotion applied across labels, every waiting Task would be promoted and a budget's queue would become first-in, first-out, so label order would decide nothing just when it matters. Inside a budget's queue, label order therefore comes before the 5-minute promotion. That would let a steady stream of higher-ordered Tasks starve a lower-ordered one, so the starvation bound moves to the budget: a Task that has waited longer than `drainOrder.maxWait` (default 1 hour, from 5 minutes to 24 hours) is promoted ahead of label order, oldest first. The runtime-capacity order across all queued Tasks in `dispatchScan` is unchanged, including its 5-minute promotion.

**Headroom.** `spec.headroom` keeps a share of each window for Tasks its selector matches, for example Tasks a person starts rather than a monitor, so a busy set of monitors can't lock people out.

When room returns, the dispatcher admits Tasks in this order on its next scan. It also requeues itself for when the next settled bucket leaves an exhausted window, so queued work doesn't wait for an unrelated event. The native path requeues for the same time.

### 7. The ledger

Three places could hold reservations and settled charges:

1. **Task status,** one reservation per Task. A resourceVersion check on one Task can't stop two writers from giving the same room to two different Tasks, and a deleted Task takes its charge with it.
2. **The usage store,** as a new storage family. That would need an optional family behind a capability and a wire service for every adapter, for state that is control state, not usage.
3. **A controller-only Lease,** like the namespace slot ledgers.

Option 3 is chosen:
- **One ledger per namespace that has budgets.** It is one coordination.k8s.io Lease in the controller namespace, named with a new prefix, `orka-token-budget-`, which joins the slot ledgers' prefixes in the Lease admission policy that restricts them to the controller (ADR 0063, "Task admission ledgers are controller-only"). It holds each budget's settled buckets, keyed by budget UID, and the namespace's open reservations: the Task's UID, the budgets that admitted it, the reserved tokens, the controller epoch and the time. `TokenBudget.status` reports the ledger but isn't the ledger.
- **Every change is a compare-and-swap.** The admitter reads the Lease uncached and writes it conditioned on its resourceVersion, as the slot ledgers do and as ADR 0067 ("Kubernetes is authoritative for ACP control records") names the resourceVersion as the compare-and-swap token. Two writers, such as an old leader that hasn't stopped yet and the new one, can't both spend the same room: the second write conflicts and reads again. A Task selected by several budgets reserves in all of them in one write.
- **Epochs void reservations that never started.** A reservation records `CurrentFence().Epoch`. A reservation on a Task that hasn't started counts only under the epoch that wrote it, following ADR 0064 ("Stale-epoch recovery runs outside dispatch slots") and ADR 0067 ("Storage record writes are epoch-fenced"): the current leader drops it and admits the Task again. A Task that started under an older epoch keeps its reservation, because its work is real. An old leader can't start an ACP Task, because moving its prompt attempt to `Reserved` is an epoch-fenced transition. Creating a native Job isn't fenced, so an old leader that hasn't yet noticed it lost the lease can still start a native Task whose reservation the new leader dropped. A leader change can therefore overshoot a window by at most the native Tasks the old leader was starting at that moment, and their usage still counts when they settle.
- **One admitter, in the leader.** The ACP dispatcher is a leader-elected runnable (ADR 0064, "Prompt streams run in a leader-elected dispatcher, not reconcile"), and the TaskReconciler runs under the leader's manager. Both paths share one in-process admitter that serializes its own ledger writes, so the compare-and-swap rarely conflicts.
- **Settlement.** When a Task reaches a terminal phase, or is deleted, the admitter moves its charge from the open reservations into the settled buckets in one write.
- **Bounded.** A ledger holds a fixed maximum of budgets and of open reservations, sized so that it fits in one object's annotations as the slot ledgers do. A budget past the maximum is `UsageUnknown`, and a Task that would need another open reservation waits as it would for room.
- **Fail closed.** If the ledger can't be read or written, the namespace's budgets admit nothing new.
- **CRD discovery.** At startup the admitter discovers whether the `TokenBudget` API is served. If it isn't, every namespace is treated as having no budget and takes today's paths.

### 8. Metering

- **A Task's share.** The admitter reads a Task's usage with `ListTaskCounterObservations` and `usage.TaskTokens`, the same attribution the usage report uses. A Session's counters are shared across its turns, so a Task that continues a Session is charged for what it sends and receives, including the history it sends again, but not for earlier turns. Reads for running Tasks are cached for at most 30 seconds.
- **The settled charge:**
  - a Task that never started, because no Job was created or its ACP prompt was never submitted, is released with no charge;
  - a Task whose usage is complete, with input and output reported for every measurement, is charged what it reported;
  - otherwise, including a Task deleted before it settled, it is charged the larger of its reservation and what it reported. Usage a runtime never reported is charged at the reservation, never at zero.
- **ACP metering waits for #1221.** Until ACP runtimes put prompt usage on the completed event, every ACP Task settles at its reservation, so a budget over ACP Tasks is a budget on estimates. The ledger marks charges that came from a reservation, and status reports them as `estimated`, so this is visible. The admission slice for ACP Tasks should land after #1221.
- **Unknown usage fails closed.** If a usage read fails, every budget in that namespace is `UsageUnknown` and admits nothing new. Running Tasks continue, and settlement waits until the read succeeds.
- **Storage contract.** Phase 1 adds no method, family or wire RPC, and doesn't change `ContractRevision`: `ListTaskCounterObservations` is already a mandatory state method (ADR 0067, "Contract revisions gate mandatory obligations"). Out-of-tree adapters serve the usage methods over the wire once #1458 lands. Until an adapter serves them, budgets on it are `UsageUnknown` and fail closed.

### 9. How budgets fit with retries, rate limits and repository monitors

#1544 and #1546 place each kind of failure: a 429 is retried where the model call is made (#1454), failed Tasks are retried with backoff and a cap (#1501), and budgets and provider errors pause work instead of failing it (#1544). Budgets follow that split.

**Retry backoff (#1501).**
- Every model call is recorded whatever its outcome, and every start reserves, so retries spend a budget like any other work.
- #1501 backs off and caps the retries for one head, and a budget bounds what all the work it selects may spend in a window. #1501 slows each item and the budget bounds the total; neither depends on the other.
- Waiting for a budget isn't failing. A queued Task hasn't failed, and a review Task that reaches its deadline before its prompt is submitted never ran. #1501's failure count should count neither.
- Until runtimes report usage on failed prompts, a failed ACP prompt settles at its reservation. An outage that fails Tasks quickly therefore drains a window with estimates and pauses the work it selects until the window recovers. That is conservative, but it measures refusals, not spend.

**Provider rate limits (#1454).** A 429 is a capacity signal, not consumption:
- A refused call is charged only the usage it reported, and a 429 never makes a budget `Exhausted`.
- Per-minute limits are handled where the call is made. The native worker's `llm.FallbackProvider` puts a provider that answers 429 into cooldown and falls back. Codex runtimes retry a confirmed 429 only on an opted-in, qualified route (#1230), and #1454 covers the direct Azure route.
- A budget can't keep a Task under a per-minute limit, because it admits whole Tasks over windows of an hour or more. It keeps the hourly, daily or monthly total under what the provider sustains, so a budget's limits should sit below the provider's capacity over the same window.
- When retries at the call run out, the Task's failure is a capacity failure: the monitor should back off (#1501) and, for a pull request Orka owns, pause (#1544), rather than create a new Task at once. ADR 0069 already counts provider capacity among the causes of `WaitingForCapacity`, but nothing classifies a provider's refusal inside a prompt today: the harness's `rate_limited` code covers only the runtime's own admission capacity. Whether admission should also hold new Tasks for a Provider that keeps refusing is open question 2.

**Repository monitors (#1544).**
- Rolling windows make every budget a rate, the shape #1544 proposes for repair budgets. A per-monitor rate is a budget that selects `orka.ai/repository-monitor`, and a namespace-wide one has an empty selector. A per-pull-request bound stays with #1544, as `maxRepairsPerPR` per window with infrastructure failures not counted. A per-pull-request token rate is open question 1.
- Before it creates a Task, a monitor checks whether a budget that would select the Task, by the labels the monitor is about to set, is `Exhausted` or `UsageUnknown`. If one is, the monitor doesn't create the Task and tries again on a later run. For a review this is a computed skip reason, `token_budget`, like `over_limit`. For an automatic repair it is a repair refusal, recorded once per head and reason (ADR 0064, "Repair refusals are recorded once per head and reason"). A full window therefore doesn't fill the cluster with queued Tasks that use up their deadlines.
- A budget skip is neither a failure nor a readiness gate. It doesn't count against #1501's failures or #1544's repair rate, and readiness is evaluated as before. Once #1544 lands, it is a Pause hold with reason `token_budget` that lifts by itself when the budget recovers, shown in the readiness status (#1543). It never becomes a "needs a person" hold.

**Per-role Sessions (#1546).**
- Each Task in a role's Session is admitted on its own. A Session holds no reservation between Tasks.
- A continuing Task is charged for the history it sends again, not for earlier turns (section 8). Sessions whose history grows need larger estimates, which an override can select by role.
- #1546 chooses between fresh Tasks and Sessions by tokens per merged pull request, rounds per pull request and repeated findings, which come from the same usage records. Budgets make no decision from them.

**Consulting a stronger model (#1495).**
- A consultation's tokens are usage of the Task that consulted, so they are charged to that Task's budgets. #1495's per-Task limits on uses and advisor tokens bound them, and the estimate for a Task whose Agent has an advisor should include them.
- A budget can't single out advisor tokens. A Task has one set of labels, so a selector can't split one Task's usage by model; that needs usage records that name the advisor role, which #1495 asks for. Phase 2 prices advisor tokens at the advisor model's price.

**Validation (#1492, #1513 to #1521).** Validation Tasks are container Tasks, so budgets never hold them (section 2). Re-reviews and repairs that an environment failure causes are charged like any work. A budget bounds what such a loop spends in a window; #1513 and #1515 (environment failures settle as needing a person), #1519 to #1521 (validation resources and timeout) and #1492 (broker failures reported, not settled as a review that skipped validation) remove the loops.

### 10. Visibility

- **Status:** `TokenBudget.status` reports, per window and unit, the limit, `used`, the part of `used` that is `estimated` because usage wasn't reported, and `reserved`. It also reports the queued Task count, whether the drain order is active, and the conditions `Exhausted` and `UsageUnknown`. Each waiting Task has the `WaitingForTokenBudget` condition.
- **Events** on the `TokenBudget` when a window becomes exhausted and when it recovers.
- **Metrics:**
  - `orka_token_budget_used_tokens` and `orka_token_budget_limit_tokens`, by budget, window and unit;
  - `orka_token_budget_queued_tasks`;
  - `orka_token_budget_wait_seconds`, how long Tasks waited for admission;
  - `orka_token_budget_charge_to_estimate_ratio`, each settled charge over its estimate.

  The last two measure a budget before anyone tunes it: what the queue costs in latency, and how far the estimates are off.
- **An external breaker stays the backstop.** An operator who also caps spend at the provider should set Orka's budgets below that cap, so Orka queues work before the provider refuses it.

### 11. Phase 2, after #159

- A limit gains an optional `microUSD` bound, priced from #159's `ModelCatalog` by provider and model (#541). A zero price is valid. A model with no price makes a money-limited budget `UsageUnknown`; token-only budgets are unaffected. A budget's limits and #159's subtree allowance are separate limits, and a Task must stay inside both.
- A budget gains `perTask.maxTotalTokens`. A Task at its ceiling stops; it isn't parked.
  - **Native AI Tasks:** the worker stops before a model call past its allowance, which is #159's worker meter.
  - **ACP Tasks:** the dispatcher cancels a prompt that reaches its ceiling through `requestACPPromptCancellation` with the `task_timeout` reason, and the Task ends `Failed` with reason `TokenLimitExceeded`. Reusing `task_timeout` leaves the harness protocol's cancel reasons unchanged: both are controller-owned limits that end the turn the same way, and the controller keeps them apart in the Task's execution reason.
  - **ACP ceilings need live usage.** The dispatcher can enforce a ceiling only if the runtime reports consumed tokens while a prompt runs. Today's runtimes report context-window occupancy mid-prompt, and #1221 adds totals only at the end of a prompt. A runtime that reports live usage says so with a new `/v2/capabilities` flag, and admission checks that flag, never the runtime's name. A Task selected by a budget with a ceiling is refused at admission when its runtime doesn't advertise the flag.

### Open questions

1. **Per-pull-request token rates.** Should a budget be able to partition by label values, for example one window per `orka.ai/github-repository` and `orka.ai/github-number` pair, so that each pull request gets its own token rate next to #1544's repair count? Phase 1 leaves per-pull-request bounds to #1544 and #1501.
2. **A provider capacity hold.** Once a Task's failure can say that the provider refused for capacity, should admission hold new Tasks for that Provider as a `WaitingForCapacity` wait, with backoff that honours `Retry-After`, instead of starting Tasks that will fail? The recommendation is yes, after #1454 and #1501 classify provider refusals. It would be a capacity wait under ADR 0069, not part of a budget.
3. **Failed prompts with no reported usage.** They settle at their reservation, which fails closed but drains a window during an outage (section 9). Keep that, or charge nothing for a prompt whose runtime reported no usage before it failed?
4. **Fair share.** Phase 1 orders a budget's queue by labels, then priority and age, with no fair share between monitors or repositories inside one budget. Is fair share needed before phase 2?
5. **A ceiling's cancel reason.** Should a per-Task ceiling get its own harness cancel reason once the runtime interface is published (#1534), instead of reusing `task_timeout`?

## Impact on existing installations

- **No `TokenBudget`, no change.** The dispatcher, the native Job path, queue order, conditions and metrics behave exactly as today. The admitter reads no usage and writes no ledger for a namespace without a budget, and an installation whose cluster doesn't serve the `TokenBudget` API is treated as having no budgets. Three things are visible without a budget: the `TokenBudget` CRD is installed, the Lease admission policy covers one more prefix, and Tasks that monitors create carry the new `orka.ai/monitor-role` label.
- **Upgrading.** Helm doesn't update CRDs, so apply the new `TokenBudget` CRD from the target chart before upgrading the controller, as `charts/orka/README.md` describes. The Task CRD doesn't change. A missing `TokenBudget` CRD means no budgets.
- **Creating a budget** affects only the Tasks it selects. Running Tasks it selects are adopted with no reservation and charged what they report when they settle; usage from before the budget existed isn't charged. Queued Tasks are admitted against it from the next scan.
- **Deleting a budget** removes its buckets from the ledger, and Tasks that waited only for it are admitted on the next scan.
- **Label-based drain order** is off until the operator sets `--token-budget-drain-order`. Without the flag, a budget's queue keeps today's order.
- **Monitors** skip creating a Task only while a budget that would select it is exhausted or unknown, so a monitor in a namespace without budgets behaves as today.

What this record amends:
- **ADR 0048** left dispatch unchanged. This record changes when dispatch happens, only for Tasks a `TokenBudget` selects, and changes dispatch order only for those Tasks and only behind `--token-budget-drain-order`.
- **The queue order in `acp_task_queue.go`.** Inside a budget's queue with label order active, label order comes before the 5-minute promotion, and `drainOrder.maxWait` is the starvation bound instead (section 6). The order across all queued Tasks is unchanged. No recorded decision covers the promotion, so none is superseded.
- **ADR 0064, "Prompt streams run in a leader-elected dispatcher, not reconcile".** The dispatcher gains one admission step, inside the same runnable. The entry stands as recorded.
- **ADR 0063, "Task admission ledgers are controller-only".** A third controller-only ledger joins the two slot ledgers and is protected the same way. The entry stands as recorded.
- **ADR 0041 and ADR 0069, "Capacity waits are retryable and bounded by the Task deadline".** Both stand as recorded: budget waits use their own condition and reasons.
- **The storage contract (ADR 0067)** is unchanged: no new obligation, no capability and no wire, so no revision bump.

## Consequences

- One Orka can run many repositories inside a fixed token budget, with work queuing in a predictable order rather than failing at a provider limit.
- A budget is only as accurate as the usage runtimes report. Until #1221 lands, budgets over ACP Tasks run on estimates, and unreported usage is always charged at its reservation, which can keep work queued longer than strictly needed.
- Configured estimates can be wrong. Too high delays work; too low lets a Task overshoot, which the window then absorbs. The charge-to-estimate metric shows the error, and phase 2's ceiling bounds the overshoot.
- A Task stays in a window from its admission until one window length after it settles, so windows err towards queueing for long Tasks.
- A leader change can overshoot a window by the native Tasks the old leader was starting at that moment (section 7).
- A coordinator whose delegated children can't fit waits until its deadline.
- New surfaces in phase 1: one CRD, one controller-only ledger Lease per namespace with budgets, a Task condition, two execution reasons, a monitor label and skip reason, a controller flag, and five metrics.
- Out of scope: #159's routing, subtree allowances and escalation; preemption; model calls made outside Tasks, such as interactive chat; fair share; per-provider capacity holds; parking a Task when its window fills.
