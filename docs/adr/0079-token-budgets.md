# 79. Token budgets as a schedulable resource

Date: 2026-12-07

## Status

Proposed. This record makes model tokens a namespaced resource that Orka admits, queues and reports, in the way Kubernetes treats CPU and memory with ResourceQuota and Pod priority. It is opt-in: an installation with no `TokenBudget` behaves exactly as before.

It lands in two phases:
- **Phase 1:** token quotas over rolling windows, admission, queueing and visibility. Phase 1 changes neither the storage contract nor the Task CRD. It measures what ACP Tasks really consume only once #1221 lands; until then it charges their estimates (section 8).
- **Phase 2, after #159:** money limits priced from #159's `ModelCatalog` (#541), and a hard per-Task ceiling.

This record builds on #159 and doesn't replace it. #159's Model Router proposes a `ModelCatalog` with prices and a conserved, per-subtree monetary ledger. This record adds a windowed quota over aggregate consumption. #159's routing, subtree allowances and outcome-based escalation stay with #159.

It supersedes one recorded decision for one case: ADR 0064's "Retry backoff keeps its slot" no longer holds for a native Task that has finished backing off and waits for a token budget (section 5). What else it amends is listed under "Impact on existing installations", and the questions it leaves open are listed at the end.

## Context

Orka records model usage but never acts on it.

What exists today:
- **Usage records.** Every model call or ACP attempt becomes a `storagev1.UsageObservation` (`pkg/storage/v1/usage.go`). An observation is a snapshot of a cumulative counter, not an event, and its input count already includes cache reads and cache writes (ADR 0067, "Usage observations are cumulative counter snapshots"). `usage.TaskTokens` turns the counters a Task touched into that Task's own share: a counter shared across a Session's turns contributes only this Task's increase (ADR 0063, "Task token attribution matches the report"). `ListTaskCounterObservations`, part of the mandatory state contract, returns the observations it needs (ADR 0067, "Shared counters need other Tasks' observations"). A monitor Task's `storagev1.UsageTask` also carries its `Role` and `WorkID`, and the usage report already computes tokens per merged pull request.
- **What is metered.** Native AI workers report each model call's tokens. A call that fails is recorded with no counts. Built-in ACP runtimes report no tokens yet: the supervisor parses the agent's prompt usage but never puts it on the completed event, and it maps mid-prompt `usage_update` notifications to context-window occupancy only (#1221).
- **How a Task is admitted.** `TaskReconciler.handlePending` takes a namespace slot with `--max-tasks-per-namespace` (`acquireNamespaceAdmission`) and a coordinator's child slot (`validateCoordinationConstraints`) before either path runs. The grants live in a Lease in the controller namespace, written after an uncached read with a resourceVersion check (`task_admission_slots.go`), and an admission policy lets only the controller write it (ADR 0063, "Task admission ledgers are controller-only"). A native AI Task then gets a Job (`createTaskJob`). An agent Task is bound to its runtime and queued (`queueACPRuntimeTask`); queueing raises its RuntimePool from zero (`ensureACPRuntimePoolDemand`). Once a Task is bound, queued or given a Job, its slot counts as in use and can't be released (`taskAdmittedByWork`).
- **A capacity queue for ACP Tasks.** The ACP dispatcher (`ACPDispatcher.dispatchScan`) orders queued agent Tasks with `sortACPTasksByQueuePriority`. `rankTaskForQueue` and `taskQueueRankLess` (`acp_task_queue.go`) age `Task.spec.priority` by 25 every 30 seconds and promote a Task that has waited 5 minutes ahead of every unpromoted one, oldest first. `reserveTask` then claims RuntimePool capacity and moves the durable prompt attempt to `Reserved` under the controller epoch. A Task without runtime capacity waits under the `WaitingForCapacity` condition, which ADR 0069 ("Capacity waits are retryable and bounded by the Task deadline") keeps for runtime and provider capacity. An agent Task's deadline runs from its creation, so time spent waiting counts against `spec.timeout` (`acpTaskDeadline`). A native Task has no deadline until its Job exists.
- **No budget.** Nothing limits how many tokens a namespace, a monitor or a kind of work may use in an hour, a day or a month.

The gap shows whenever work fails, loops or arrives in a burst:
- **Retries without backoff.** Until #1552, a failed review Task was recreated on the next inventory run, about every 30 seconds while a workflow was managed. #1501 counted 16 review Tasks in 12 minutes for one monitor while the provider refused requests, and #1546 one pull request with 14 failed reviews in 23 minutes while the provider was rate limiting.
- **Rate limits nobody retried.** On the direct Azure OpenAI route a 429 reached Codex once and no layer retried it, so the prompt failed and its Task with it (#1454). #1551 adds an opt-in retry of upstream 429s to the provider auth proxy.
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
  name: daily
  namespace: team-a
spec:
  selector: {}                      # a label selector over Tasks; empty selects every type: agent and type: ai Task
  limits:
    - window: Day                   # Hour | Day | Month; at most one limit per window
      totalTokens: 40000000         # required: input (cache reads and writes included) plus output
                                    # inputTokens and outputTokens are optional (section 3)
  estimates:
    default: 500000                 # required, in total tokens
    overrides:                      # optional; first match wins
      - selector:
          matchLabels:
            orka.ai/monitor-role: review
        totalTokens: 600000
  headroom:                         # optional: a share kept for Tasks people start
    selector:
      matchExpressions:
        - key: orka.ai/repository-monitor
          operator: DoesNotExist
    percent: 10
status:
  windows: [...]                    # per window and unit: limit, used, estimated, reserved
  queuedTasks: 3
  conditions: [...]                 # Exhausted, UsageUnknown
```

`TokenBudget` is operator policy. Orka ships admin and viewer roles for it and no editor role, as it does for `GatewayClass`, and leaves it out of the API editor role (`config/rbac/api_editor_role.yaml`), which can only read `GatewayClass`. A caller who can create Tasks therefore can't edit or delete the budgets that bind them.

### 2. Selection

A `TokenBudget` selects Tasks in its own namespace with `spec.selector`, a standard `metav1.LabelSelector`. It selects only `type: agent` and `type: ai` Tasks. Container Tasks make no model calls, so a repository validation Task, which is a container Task (`buildRepositoryValidationTask`), never waits for a budget, and neither does the review that is waiting for it. Several budgets may select one Task, and the Task must fit all of them, as with overlapping ResourceQuotas. The CRD names no monitor kinds, roles or other values: what a budget covers and how it estimates are expressed with labels, and so is the optional drain order (section 6).

Monitors already set `orka.ai/repository-monitor`, `orka.ai/github-repository` and `orka.ai/github-number` on the Tasks they create, so a budget can cover one monitor or one repository. Monitors write these values with `labels.SelectorValue`, and a selector must use the value as written: `owner/repo` isn't a valid label value, so the repository label holds an encoded form of it.

Monitors also start setting `orka.ai/monitor-role`, so a budget can tell a review from a repair before any usage exists. Its value is the action name that `RepositoryMonitorDesiredActionForActionKind` gives for the Task's action, such as `review`, `repair`, `plan` or `implement`. That isn't always the value recorded as the Task's usage role: an issue action records its action kind, such as `issue_plan`, and that stays as it is. Nothing in the core reads the label. It is one label key a budget may select by and the drain order may sort by.

Delegated children carry only the labels delegation gives them (`delegate_task.go`), not their parent's. A budget therefore matches a delegated child, for selection, estimates, headroom and drain order, by its effective labels: its parent's effective labels, up to the coordination root, plus the child's own labels for keys the parent doesn't set. The parent is the Task the child is pinned to by owner reference or parent UID annotation, as for child slots (`taskAdmissionChildOf`). A continuation that resumes a parked turn (ADR 0041) keeps only some of its predecessor's labels (`buildTaskContinuation`), so it is matched the same way, by its predecessor's effective labels. If the parent or predecessor can't be read, the Task waits; if it is gone, the Task's own labels apply. The labels aren't copied onto the Task, because monitors find their own Tasks by them. Effective labels give a Task nothing its creator couldn't get by setting its labels, so a forged link only changes which label-selected budgets select it, never lets it escape one with an empty selector. A per-monitor or per-repository budget therefore covers the work its Tasks delegate, and those children don't take the headroom kept for Tasks people start.

A budget's labels are like any label a namespace member can set: they sit inside the namespace's trust boundary. A namespace member who relabels a Task moves it between budgets whose selectors they can target, but can't escape a budget with an empty selector. The budgets that admitted a start are recorded with its reservation (section 7), so relabelling a running Task changes nothing.

A budget also trusts whatever reports a Task's usage. Orka's worker meters a native AI Task from its Provider's responses, and an agent Task's runtime reports its own. Anyone who can create or edit the Agent, Provider or AgentRuntime a Task runs on, which the API editor role allows, controls what that Task reports. As with Agent ceilings in ADR 0048, RBAC over those objects is the boundary: a budget binds the callers who create Tasks, not the editors of what they run on.

### 3. Units

Phase 1 counts tokens. A budget has at most one limit per window, and every limit sets `totalTokens`, so a burst is always charged ahead of use (section 5). `inputTokens` and `outputTokens` are optional extra bounds. Input includes cache reads and cache writes, as it does in the usage records, so `totalTokens` is input plus output, the same total the usage report shows. Cache reads and writes are breakdowns of input, not separate limits. Tokens need no price table.

A charge that isn't fully reported (section 8) counts in full against every unit the budget limits, because Orka can't tell how it splits between input and output. Until #1221 every agent start is such a charge, so `inputTokens` and `outputTokens` limits suit budgets over Tasks that report their usage.

Money limits come in phase 2, with #159. In phase 1 the field doesn't exist in the API, so the money unit isn't fixed before #159 settles the catalog it depends on, and adding the optional field later is a compatible change.

### 4. Windows

Windows are rolling: 1 hour, 24 hours and 30 days. Calendar windows were rejected because every queued Task would become admissible at the reset, which recreates the burst budgets exist to prevent.

A window is kept as a ledger of charges (section 7), not computed from usage records:
- **A start counts in a window from the moment it is admitted until one window length after it settles.** A start is one Job of a native AI Task, so each `RetryPolicy` retry and autonomous iteration is a new start, or one agent Task: agent Tasks support neither retries nor autonomous iterations (`agentV2RuntimeUnsupportedReason`), so every prompt attempt one makes belongs to its one start. While it runs, it is charged the larger of its reservation and the usage it has reported. When it settles, its final charge (section 8) is added to the ledger at the settlement time.
- **Settled charges are kept in time buckets:** one minute for the Hour window, fifteen minutes for Day and six hours for Month. A charge leaves a window at most one bucket late, never early. A long start's usage therefore stays in a window somewhat longer than it would by the time each token was used, which errs towards queueing.
- **Why not sum usage records.** `LoadUsage` selects work and Tasks by when they started and returns the whole history of their counters. A sum over it would count consumption from before the window, would need a pre-window baseline for every cumulative counter, and would miss a long Task that started before the window. `usage.TaskTokens` already gets each Task's share right, including shared and cumulative counters, so the ledger only has to remember each start's share and when it settled.

Because settled charges live in the ledger, deleting a Task, pruning old usage records or changing leaders loses no charge.

### 5. Admission

**Where.** Admission happens in `TaskReconciler.handlePending`, before a start is created:
- a native Task with a Session takes its Session lock (`acquireSessionLock`) first, as today, and keeps it until it completes, so it may hold the lock while it waits for a budget; only Tasks of the same Session wait for that lock, and a Task waiting for it hasn't reached any budget yet;
- it checks for room before the Task takes a namespace slot (`acquireNamespaceAdmission`), so a Task that can't fit takes no slot;
- it reserves after the namespace and child slots are taken, and before the agent Task is bound and queued (`ensureAgentExecutionBinding`, `queueACPRuntimeTask`) or the native Job is created;
- if the reservation is refused, it releases the slots it took, and the Task waits.

A Task waiting for a budget therefore holds no namespace slot and no child slot, and creates no RuntimePool demand. The alternative was to reserve inside `reserveTask`, after the dispatcher's capacity claim. A Task waiting for a budget would then already be queued: it would hold its namespace slot, which can't be released once a Task is queued, and keep its RuntimePool awake. The cost of admitting first is that an agent Task waiting in the capacity queue holds its budget reservation, so room can sit reserved behind a full RuntimePool. A start that never happens is released with no charge (section 8). The dispatcher doesn't change.

**Each start is admitted.** An agent Task is one start, admitted once, before it is bound. A native Task that goes back to `Pending` for a `RetryPolicy` retry or an autonomous iteration settles its previous start and is admitted again before its next Job:
- A retry first finishes its backoff, keeping its grants as ADR 0064 records ("Retry backoff takes durable grants").
- If the next start then doesn't fit, the Task gives up its namespace and child grants while it waits, as a Task held in one admission scope does in the others (ADR 0064, "Held Tasks release grants in other scopes"), and `taskAdmissionRetryPending` stops counting it as admitted. That supersedes ADR 0064's "Retry backoff keeps its slot" for this case, so a budget wait never holds a slot that Tasks outside the budget need. When the budget has room, the Task takes its slots again in admission order before it reserves.
- It keeps its Session lock, which only Tasks of the same Session wait for.

A start's reservation is keyed by the Task's UID and the start, so an admission step that runs again, for example after a restart, finds the reservation and doesn't reserve twice.

**Estimates.** In each budget that selects it, a start's estimate is a number of total tokens: the `totalTokens` of the first of that budget's `spec.estimates.overrides` whose selector matches the Task, or else the budget's `spec.estimates.default`. A reservation records one amount per budget. Estimates learned from history are left to a later record. Status and metrics report each settled charge against its estimate (section 10), so estimates can be tuned from measurements first.

**Room.** In a budget, a Task that doesn't match `spec.headroom.selector` may use only `limit × (100 − headroom.percent) / 100` of each limit; a Task that matches may use the whole limit. The CRD keeps `headroom.percent` from 1 to 99, every limit at least 100 tokens and every estimate at least 1 token, so every share is positive and no start reserves nothing.

**The check.** In every budget that selects the Task and every window:
- **`totalTokens` limits** take the estimate: the start fits when `used + reserved + estimate <= room`. `used` is what settled starts were charged plus what running starts have reported, and `reserved` is the part of running starts' reservations that their reported usage doesn't yet cover.
- **`inputTokens` and `outputTokens` limits** take no estimate: the start fits while `used < room`. Every start admitted while one of these limits has room can overshoot it by what it uses; the `totalTokens` reservations bound how many such starts a burst admits.

**Clamping.** In each budget, an estimate larger than the room the Task may use is clamped to that room: the budget's smallest `totalTokens` limit, less the headroom share when the Task doesn't match the budget's headroom selector. Every start can therefore fit once each budget's windows are empty. A clamped start reserves less than its estimate, so if its usage goes unreported it is still charged its whole estimate (section 8).

**Waiting.** A start that doesn't fit isn't failed or retried. The Task stays in phase `Pending`, unbound and without a Job, and the reconciler requeues it. It gets a new Task condition, `WaitingForTokenBudget`, which is `True` with reason `NoRoom` or `BudgetUsageUnknown` and a message naming the budget, window and unit, and turns `False` with reason `Admitted` once the start is reserved. A budget is Orka's own policy, not capacity, so budget waits don't use `WaitingForCapacity`, which ADR 0069 keeps for runtime and provider capacity, or the generic `AtCapacity` reason (ADR 0041). A Task waiting for a budget can always be told apart from one waiting for a runtime.

**Deadlines.** An agent Task's deadline runs from its creation, so an agent Task that waits past it is cancelled before runtime admission (`pendingAgentTaskDeadline`), having never run. A native Task has no deadline before its Job exists, so it waits as long as its start doesn't fit, as it does for a namespace slot today (open question 6).

**Nothing is preempted.** A running Task is never stopped to make room for another. A window that fills up mid-start doesn't stop it; its usage counts against the window. In phase 2 a per-Task ceiling bounds that overshoot.

**Delegated children** are admitted like any Task their budgets select: they reserve their own estimates and wait in the queue like any Task. A running coordinator's reservation counts against its own children, so a coordinator whose children can't fit can wait on room it holds itself, until its own deadline; a native coordinator without `spec.timeout` has none (open question 6). Whether a child may use its coordinator's unspent reservation is open question 8. #159's subtree allowances stay with #159.

Budgets are namespaced, as ResourceQuota is. A child delegated into another namespace (`task_namespace`, allowed unless namespace isolation is enforced) is admitted against that namespace's budgets by its own labels, not against its parent's. Where budgets must bound delegated work, enforce namespace isolation for delegation or budget the target namespaces too.

### 6. Drain order

A budget's queue is the `Pending` Tasks it selects whose next start is waiting for room in it. When a budget has more queued Tasks than room, it admits only the head of its queue. There is no backfill: if the head doesn't fit in this budget, smaller Tasks behind it wait too, so a stream of small Tasks can't starve a large one.
- **One order for every budget.** Every budget in a namespace orders its queue the same way, so a Task ahead in one budget's queue is ahead in all of them, as the slot ledgers order claimants the same way in every scope (ADR 0064, "Claimants are ordered oldest first in every scope"). Admission walks the waiting Tasks in that order, so whether a Task ahead holds a queue is settled before any Task behind it is considered, and two Tasks selected by the same budgets can't each hold the room the other needs.
- **Headroom has its own queue.** Tasks that match `spec.headroom.selector` queue separately from the rest, and a refused head holds only its own queue, so a monitor Task refused for the headroom share never holds back a Task a person started. A headroom Task whose estimate is larger than the share can still wait while other work keeps the rest of the window in use (open question 9).
- **Only a wait for room here holds the queue.** A Task waiting for a Session lock or a slot, or refused only by another budget, isn't waiting for room in this budget, so it holds back nothing here, and nothing holds room for it. A Task that fits but then waits for a slot can lose the room to Tasks that win slots first; its reservation is then refused, and it waits at its old place in the queue. Holding the room for it instead could deadlock: the slot it waits for may belong to a running coordinator that is waiting for a child that needs that room. A Task selected by several budgets can wait longer than its place in one queue suggests.
- Tasks that no budget refuses are unaffected.

**Default order.** The order is today's queue order function, `rankTaskForQueue` and `taskQueueRankLess`, with the time the Task's start first waited for a budget as its queue time. That function moves, unchanged, into a small package with no controller dependencies, so the dispatcher and the budget evaluator share one implementation. As in today's capacity queue, a Task that has waited 5 minutes is promoted, so a wait longer than that drains oldest first and priority stops deciding. Label order below is how budgets keep an order through long waits.

**Label-based order, behind a flag.** The controller flag `--token-budget-drain-order` (default unset) takes a label key and a list of its values, for example `orka.ai/monitor-role=review,repair,triage,research,plan,implement`. When it is set, every budget's queue sorts by the position of the Task's value for that key in the list. A Task without the label, or with a value not in the list, drains after every listed value. Within one value, the default order applies. The values are free-form: neither the flag nor the CRD gives meaning to any of them. The order is a controller flag rather than a field of each budget so that all budgets keep one order.

**Interaction with the 5-minute promotion.** If the promotion applied across labels, every waiting Task would be promoted and label order would decide nothing just when it matters. With label order set, it therefore comes before the 5-minute promotion. That would let a steady stream of higher-ordered Tasks starve a lower-ordered one, so the starvation bound moves to the budget queue: a Task that has waited longer than `--token-budget-drain-max-wait` (default 1 hour, from 5 minutes to 24 hours) is promoted ahead of label order, oldest first. An agent Task without `spec.timeout` is cancelled after 30 minutes (`DefaultAgentTaskTimeout`), before the default bound, so under label order low-ranked agent work needs a longer timeout or a shorter bound. The dispatcher's capacity queue is unchanged, including its 5-minute promotion.

When room returns, the reconciler admits Tasks in this order. It requeues each waiting Task for the earliest of its deadline, the time the next settled bucket leaves a window that refused it, one bucket width of that window, and five minutes, so a change in queue order such as a promotion, or room under the reservation maximum, is seen within five minutes. Every ledger write that settles, releases or admits a start, a waiting Task that leaves the queue without being admitted (cancelled, deleted or relabelled), and a change to a budget wake that budget's waiting Tasks, and a Task waiting with reason `BudgetUsageUnknown` is retried every 30 seconds. An agent Task past its deadline is therefore cancelled on time, and no waiting Task goes more than five minutes without being checked again.

### 7. The ledger

Three places could hold reservations and settled charges:

1. **Task status,** one reservation per Task. A resourceVersion check on one Task can't stop two writers from giving the same room to two different Tasks, and a deleted Task takes its charge with it.
2. **The usage store,** as a new storage family. That would need an optional family behind a capability and a wire service for every adapter, for state that is control state, not usage.
3. **A controller-only Lease,** like the namespace slot ledgers.

Option 3 is chosen:
- **One ledger per namespace that has budgets.** It is one coordination.k8s.io Lease in the controller namespace, named with a new prefix, `orka-token-budget-`, which joins the slot ledgers' prefixes in the Lease admission policy that restricts them to the controller (ADR 0063, "Task admission ledgers are controller-only"). It holds each budget's settled buckets, keyed by the budget's name, and one open reservation per running or admitted start: the Task's UID and start, the time, and, for each budget counting the start, its estimate, the amount reserved and the usage the Task had reported when that budget began counting it. Settlement uses the recorded estimate, so relabelling or deleting a Task, or changing a budget, while a start runs doesn't lower what it is charged. It also records the namespace's UID; a ledger whose UID doesn't match the namespace is discarded, so a namespace deleted and recreated under the same name starts empty, as usage records are scoped by namespace UID. `TokenBudget.status` reports the ledger but isn't the ledger.
- **Every change is a compare-and-swap.** The admitter reads the Lease uncached and writes it conditioned on its resourceVersion, as the slot ledgers do and as ADR 0067 ("Kubernetes is authoritative for ACP control records") names the resourceVersion as the compare-and-swap token. Two writers, such as an old leader that hasn't stopped yet and the new one, can't both spend the same room: the second write conflicts and reads again. A start selected by several budgets reserves in all of them in one write.
- **Reservations belong to starts, not leaders.** A reservation stays until its start settles, whichever leader wrote it. A new leader continues each admitted start from its open reservation: it binds and queues the agent Task, or creates the Job, which finds a Job an old leader already created. Nothing is voided on a leader change, so a leader change never leaves an admitted start without its reservation.
- **Admission runs in the leader.** The TaskReconciler runs under the leader's manager and serializes its own ledger writes, so the compare-and-swap rarely conflicts.
- **Settlement happens once.** When a native start's Job ends or its Task returns to `Pending` for its next start, or when a Task reaches a terminal phase or is deleted, the admitter moves the start's charge from its open reservation into the settled buckets in one write. A start has exactly one open reservation, so it is settled exactly once. The admitter lists the namespace's Tasks after each ledger read, as the slot ledgers do (ADR 0064, "Scope Tasks are listed after each ledger read"), and settles the reservation of any Task that no longer exists or has finished, so a Task deleted without its finalizer running, or one that finished while nothing settled it, doesn't hold room.
- **Adoption.** A queued or running start that a selecting budget isn't counting yet is adopted by that budget, either on its Task's next reconcile or in the pass over the namespace's Tasks that follows a ledger read, whichever comes first. When the admitter first reads a budget, or a change to its selector, it adopts every open start the budget selects in that pass before it admits anything against the budget, and the budget is `UsageUnknown` until it has, so a new or widened budget never admits work as if in-flight starts weren't there. Each adoption works the same way: the budget's estimate is added to the start's reservation, even past the room, with the usage the Task had reported then as that budget's baseline, so the budget charges only later usage. That covers starts made before the budget existed or its selector changed, before the controller supported budgets, or before their Task was reconciled after the budget appeared; bound and queued agent Tasks, which don't pass the admission point again; and starts that other budgets already count. Adoption never refuses or stops a start, and a budget that stops selecting a start keeps counting it until it settles. The maximum on open reservations therefore bounds admission, not adoption. If the ledger can't hold another adoption, the budgets that select that start are `UsageUnknown` and admit nothing new until it can. The start is then adopted with its usage as of when the budget's current selector was first read, which the ledger records for each budget and the usage records can still give, so the wait loses no usage.
- **History survives the budget object.** Buckets are keyed by the budget's name, so deleting and recreating a budget, as a GitOps replace does, doesn't reset its windows. A deleted budget's buckets are dropped once their last charge has left the Month window, or sooner, oldest deletion first, when a live budget needs their place in the ledger.
- **Rebuilding a lost ledger.** If a namespace's ledger is missing while its budgets report usage in status, the admitter rebuilds it from that status without lengthening any window. Status reports `used` for all three windows, whether or not the budget limits them. The tokens a window reports beyond the next shorter window are placed at the latest time they could have been spent: the Hour window's now, the rest of the Day window's an hour ago, and the rest of the Month window's a day ago. Open starts are adopted again rather than charged their reservations. A rebuild loses only usage charged after status was last written.
- **Bounded.** A ledger holds a fixed maximum of budgets and of open reservations, each reservation with an entry for every budget, sized so that it fits in one object's annotations as the slot ledgers do. A budget past the maximum is `UsageUnknown`, and a start whose admission would need another open reservation waits as it would for room. The reservation maximum therefore also caps how many budgeted starts one namespace has queued or running at once; the ledger slice fixes both maximums and documents them with the CRD, and a Task waiting on one says so in its condition message. A ledger is deleted once its namespace has no budgets, no open reservations and no charge left in any window.
- **Fail closed.** If the ledger can't be read or written, the namespace's budgets admit nothing new.
- **Discovery.** The admitter watches for the `TokenBudget` API. Until it is served there are no budgets, and once it appears budgets apply without a controller restart. While it is served, a leader admits no start of an agent or AI Task until it has read the budgets once, so a new leader never admits past a budget it hasn't seen. After that, an error reading budgets makes the namespaces that had budgets `UsageUnknown` rather than unlimited, and a budget created while reads fail adopts the starts it selects once it is read.
- **Unknown fields fail closed.** The admitter reads budgets with a decoder that rejects fields it doesn't know, as ADR 0048's Agent decoder does, but fails only that budget: it is `UsageUnknown` and admits nothing it selects, the per-object failure #1035 asks for Agents. A controller that predates a budget feature therefore never runs a budget without it. For that, the CRD keeps unknown fields in `spec` and in each object nested in it, as `AgentRuntimeCeiling` does for ADR 0048's decoder, so the API server prunes nothing before the decoder sees it, and a misspelled bound fails its budget instead of vanishing. A budget that can't be decoded selects every agent and AI Task in its namespace, unless its selector decodes on its own.

### 8. Metering

- **A start's share.** The admitter reads a Task's usage with `ListTaskCounterObservations` and `usage.TaskTokens`, the same attribution the usage report uses. In each budget, a start is charged the Task's usage at settlement less the usage recorded when that budget began counting it. A Session's counters are shared across its turns, so a Task that continues a Session is charged for what it sends and receives, including the history it sends again, but not for earlier turns. Reads for running starts are cached for at most 30 seconds.
- **The settled charge:**
  - a start that never ran, because its Job was never created or its agent Task never submitted a prompt, is released with no charge. Every other start is charged as below, including a native start whose Pods may never have started the worker, since its Pods can't prove that once a retry deletes the Job (open question 10);
  - a start whose usage is complete, with at least one measurement and input and output reported for every one, is charged what it reported;
  - otherwise, including a start that ran but recorded no measurement and a start whose Task was deleted before it settled, it is charged the larger of the estimate recorded with its reservation and what it reported, which is never less than its reservation. A worker that runs records nothing when it has no usage recorder (`withWorkerUsage`), so a start that ran without measurements may still have called a model. Usage that was never reported is charged at the estimate, never at zero, and never at a clamped reservation. A native call that fails is recorded with no counts, so a start that saw a 429, a 5xx or a retried call settles at no less than its estimate (open question 3).
- **ACP metering waits for #1221.** Until ACP runtimes put prompt usage on the completed event, every agent Task settles at its estimate, so a budget over agent Tasks is a budget on estimates. The ledger marks charges that came from an estimate, and status reports them as `estimated`, so this is visible. The admission slice for agent Tasks should land after #1221.
- **Unknown usage fails closed.** If a usage read fails, every budget in that namespace is `UsageUnknown` and admits nothing new. Running starts continue, and settlement waits until the read succeeds.
- **Usage that can't be attributed** settles at once instead of waiting. If a start's usage reads but its totals are out of range (`usage.ErrTotalsOutOfRange`, which Session turn accounting treats as zero and the usage report refuses), the start is charged each budget's largest `totalTokens` limit, so it exhausts every window until the charge leaves it.
- **Storage contract.** Phase 1 adds no method, family or wire RPC, and doesn't change `ContractRevision`: `ListTaskCounterObservations` is already a mandatory state method (ADR 0067, "Contract revisions gate mandatory obligations"). Out-of-tree adapters serve the usage methods over the wire once #1458 lands. Until an adapter serves them, budgets on it are `UsageUnknown` and fail closed.

### 9. How budgets fit with retries, rate limits and repository monitors

#1544 and #1546 place each kind of failure: a 429 is retried where the model call is made (#1454), failed Tasks are retried with backoff and a cap (#1501, now #1552), and budgets and provider errors pause work instead of failing it (#1544). Budgets follow that split.

**Retry backoff (#1501, #1552).**
- Every model call is recorded whatever its outcome, and every start reserves, so retries spend a budget like any other work.
- #1552 backs off and caps the failed reviews of one head, and a budget bounds what all the work it selects may spend in a window. The backoff slows each item and the budget bounds the total; neither depends on the other.
- Waiting for a budget isn't failing. A Task waiting for admission hasn't failed, and a review Task cancelled at its deadline before admission never ran. #1552 counts a cancelled review as a failed attempt (`repositorymonitor_review_ingest.go`), and it counts consecutive `failed` verdicts, stopping at the first other one (`repositorymonitor_review_backoff.go`). Requirement on the monitor slice: record a review cancelled before admission while it waited for a budget so that this backoff neither counts it nor ends its run of failures at it.
- Until runtimes report usage on failed calls and prompts, a start that fails that way settles at no less than its estimate. An outage that fails starts quickly therefore drains a window with estimates and pauses the work it selects until the window recovers. That is conservative, but it measures refusals, not spend (open question 3).

**Provider rate limits (#1454).** A 429 is a capacity signal: the provider refused the call; it didn't process it.
- A 429 never counts as consumption Orka saw. Because a refused call reports no counts, though, the start it belongs to settles at no less than its estimate, like any start with unreported usage.
- Per-minute limits are handled where the call is made. The native worker's `llm.FallbackProvider` puts a provider that answers 429 into cooldown and falls back. Codex runtimes retry a confirmed 429 only on an opted-in, qualified route (#1230), and on the direct Azure route #1551 lets the provider auth proxy retry upstream 429s before it relays them (#1454).
- A budget can't keep a Task under a per-minute limit, because it admits whole starts over windows of an hour or more. It keeps the hourly, daily or monthly total under what the provider sustains, so a budget's limits should sit below the provider's capacity over the same window.
- When retries at the call run out, the Task's failure is a capacity failure: the monitor backs off (#1552) and, for a pull request Orka owns, should pause (#1544), rather than create a new Task at once. ADR 0069 already counts provider capacity among the causes of `WaitingForCapacity`, but nothing classifies a provider's refusal inside a prompt today: the harness's `rate_limited` code covers only the runtime's own admission capacity. Whether admission should also hold new Tasks for a Provider that keeps refusing is open question 2.

**Repository monitors (#1544).**
- Rolling windows make every budget a rate, the shape #1544 proposes for repair budgets. A per-monitor rate is a budget that selects `orka.ai/repository-monitor`, and a namespace-wide one has an empty selector. A per-pull-request bound stays with #1544, as `maxRepairsPerPR` per window with infrastructure failures not counted. A per-pull-request token rate is open question 1.
- Before it starts work of its own, a monitor asks the admitter whether a Task with the labels it is about to set would be admitted now: the same check as admission, with that Task's estimate and room in each budget that would select it, headroom included, and behind the Tasks already waiting in the queue it would join. Within one run, the check also counts the Tasks the run has already created as waiting ahead of the next. A budget that is `UsageUnknown` admits nothing. If the Task would be admitted, the monitor creates it. If it wouldn't, the monitor still creates it while none of its own Tasks is waiting for a budget, so its larger work queues and holds the queue against smaller work behind it, and each monitor has at most one Task waiting at a time. Otherwise it doesn't create the Task and tries again on a later run:
  - for a review, this is a computed skip reason, `token_budget`, like `over_limit`;
  - for an automatic repair, the monitor doesn't enqueue the repair and leaves the item's repair state as it is. It records the skip as an event once per head and reason, as repair refusals are recorded (ADR 0064, "Repair refusals are recorded once per head and reason"), but doesn't refuse the repair, because a refusal marks the repair failed and fails readiness;
  - an issue action waits for a later run in the same way.
- A command from a person still creates its Task, which waits for the budget like any Task, so the request isn't dropped.
- A budget skip is neither a failure nor a readiness gate. It doesn't count against #1552's failed reviews or #1544's repair rate, and readiness is evaluated as before. Once #1544 lands, it is a Pause hold with reason `token_budget` that lifts by itself when the budget recovers, shown in the readiness status (#1543). It never becomes a "needs a person" hold.
- A full window therefore doesn't fill the namespace with waiting monitor Tasks that use up their deadlines: each monitor keeps at most one waiting, apart from a Task created when the check passed that loses the room to other work first. If a waiting Task's deadline passes before it is admitted, the monitor may create another on a later run.

**Per-role Sessions (#1546).**
- Each Task in a role's Session is admitted on its own. A Session holds no reservation between Tasks.
- A continuing Task is charged for the history it sends again, not for earlier turns (section 8). Sessions whose history grows need larger estimates, which an override can select by role.
- #1546 chooses between fresh Tasks and Sessions by tokens per merged pull request, rounds per pull request and repeated findings, which come from the same usage records. Budgets make no decision from them.

**Consulting a stronger model (#1495).**
- A consultation's tokens are usage of the Task that consulted, so they are charged to that Task's budgets. #1495's per-Task limits on uses and advisor tokens bound them, and the estimate for a Task whose Agent has an advisor should include them.
- A budget can't single out advisor tokens. A Task has one set of labels, so a selector can't split one Task's usage by model; that needs usage records that name the advisor role, which #1495 asks for. Phase 2 prices advisor tokens at the advisor model's price.

**Validation (#1492, #1513 to #1521).** Validation Tasks are container Tasks, so budgets never hold them (section 2). Re-reviews and repairs that an environment failure causes are charged like any work. A budget bounds what such a loop spends in a window; #1513 and #1515 (environment failures settle as needing a person), #1519 to #1521 (validation resources and timeout) and #1492 (broker failures reported, not settled as a review that skipped validation) remove the loops.

### 10. Visibility

- **Status:** `TokenBudget.status` reports, per window and unit, the limit, `used`, the part of `used` that is `estimated` because usage wasn't reported, and `reserved`. It also reports the queued Task count and the conditions `Exhausted` and `UsageUnknown`. `Exhausted` is `True` while some window's `used` and `reserved` together reach its limit, so nothing more fits, even in the headroom share. Whether a particular Task fits is the admission check, which is what monitors ask (section 9). Each waiting Task has the `WaitingForTokenBudget` condition.
- **Events** on the `TokenBudget` when a window becomes exhausted and when it recovers.
- **Metrics:**
  - `orka_token_budget_used_tokens` and `orka_token_budget_limit_tokens`, by budget, window and unit;
  - `orka_token_budget_queued_tasks`;
  - `orka_token_budget_wait_seconds`, how long Tasks waited for admission;
  - `orka_token_budget_charge_to_estimate_ratio`, each settled charge over its estimate.

  The last two measure a budget before anyone tunes it: what the queue costs in latency, and how far the estimates are off.
- **An external breaker stays the backstop.** An operator who also caps spend at the provider should set Orka's budgets below that cap, so Orka queues work before the provider refuses it.

### 11. Phase 2, after #159

- A limit gains an optional `microUSD` bound, priced from #159's `ModelCatalog` by provider and model (#541). A zero price is valid. A model with no price makes a money-limited budget `UsageUnknown`; token-only budgets are unaffected. This answers #159's open question of a namespace cap: a namespace-wide cap is a `TokenBudget`. A budget's limits and #159's subtree allowance are separate limits, and a Task must stay inside both.
- A budget gains `perTask.maxTotalTokens`. A Task at its ceiling stops; it isn't parked.
  - **Native AI Tasks:** the worker stops before a model call past its allowance, which is #159's worker meter.
  - **Agent Tasks:** the dispatcher cancels a prompt that reaches its ceiling through `requestACPPromptCancellation` with the `task_timeout` reason, and the Task ends `Failed` with reason `TokenLimitExceeded`. Reusing `task_timeout` leaves the harness protocol's cancel reasons unchanged: both are controller-owned limits that end the turn the same way, and the controller keeps them apart in the Task's execution reason.
  - **Agent ceilings need live usage.** The dispatcher can enforce a ceiling only if the runtime reports consumed tokens while a prompt runs. Today's runtimes report context-window occupancy mid-prompt, and #1221 adds totals only at the end of a prompt. A runtime that reports live usage says so with a new `/v2/capabilities` flag, and admission checks that flag, never the runtime's name. Static capability claims on an `AgentRuntime` must match what the runtime advertises (`agent_runtime_crd_types.go`), so `AgentRuntime` gains a matching field, as it has for `supportsDrain`. A Task selected by a budget with a ceiling whose runtime doesn't advertise the flag is refused: it fails before its first start, with reason `TokenLimitUnsupported`, rather than waiting for a capability its runtime may never gain.

### Open questions

1. **Per-pull-request token rates.** Should a budget be able to partition by label values, for example one window per `orka.ai/github-repository` and `orka.ai/github-number` pair, so that each pull request gets its own token rate next to #1544's repair count? Phase 1 leaves per-pull-request bounds to #1544 and #1552.
2. **A provider capacity hold.** Once a Task's failure can say that the provider refused for capacity, should admission hold new Tasks for that Provider as a `WaitingForCapacity` wait, with backoff that honours `Retry-After`, instead of starting Tasks that will fail? The recommendation is yes, once a Task's failure can say that the provider refused for capacity (#1454). It would be a capacity wait under ADR 0069, not part of a budget.
3. **Failed calls and prompts with no reported usage.** A start with one settles at its estimate, which fails closed but drains a window during an outage (section 9). Keep that, or charge nothing for a call or prompt that the provider refused before it processed anything, once that can be told apart from usage that was lost?
4. **Fair share.** Phase 1 orders a budget's queue by labels, then priority and age, with no fair share between monitors or repositories inside one budget. Is fair share needed before phase 2?
5. **A ceiling's cancel reason.** Should a per-Task ceiling get its own harness cancel reason once the runtime interface is published (#1534), instead of reusing `task_timeout`?
6. **Native waits.** A native Task has no deadline before its Job exists, so it can wait for a budget until a Month window recovers. Should its `spec.timeout` count from creation while it waits, as an agent Task's does? A native coordinator without `spec.timeout` would then also stop waiting for children that can't fit.
7. **Clearing a window.** An incident whose starts settle at their estimates can fill a Month window for 30 days, and phase 1 offers only raising the limit or renaming the budget. Should a budget's admin be able to drop its charges up to a point in time, for example with an annotation on the `TokenBudget`?
8. **Children and their coordinator's reservation.** A running coordinator's reservation counts against its own children, so it can wait on room it holds until its deadline. Should a child draw on its running ancestors' unspent reservations, and skip its queue's head when they cover it? A design would have to trust only a link Orka has verified (Task provenance admission and the coordination owner reference it checked, as ADR 0041 requires for continuation lineage, including continuations of such children), share that room between siblings, bound the overshoot across nested delegation (`coordination.maxDepth`), and keep children from taking fresh room ahead of the head.
9. **A headroom Task larger than the share.** It waits while other work keeps the rest of the window in use, and with no backfill it holds up every person's Task behind it. Should it be admitted once the headroom share is free, reserving all the room left? A design would have to keep such starts to one at a time per budget as windows age and starts settle.
10. **Proving a native start never ran.** A native start whose Pods never started the worker container, because its image couldn't be pulled or it was never scheduled, is charged its estimate, since a retry deletes the Job and an evicted Pod is replaced (`job_builder.go`), so its Pods can't prove it. Should the worker record a marker before its first model call, so that a start without one, and with no usage, is released with no charge?

## Impact on existing installations

- **No `TokenBudget`, no change.** The Task reconciler, the dispatcher, queue order, conditions and metrics behave exactly as today. The admitter reads no usage and writes no ledger for a namespace without a budget, and an installation whose cluster doesn't serve the `TokenBudget` API has no budgets. Three things are visible without a budget: the `TokenBudget` CRD and its roles are installed, the Lease admission policy covers one more prefix, and Tasks that monitors create carry the new `orka.ai/monitor-role` label. A new leader also admits no agent or AI Task until it has listed budgets once (section 7), which normally costs one list call. If listing keeps failing while the API is served, for example because the controller's RBAC lost the rule, agent and AI Tasks wait in every namespace until it succeeds.
- **Upgrading.** Helm doesn't update CRDs, so apply the new `TokenBudget` CRD from the target chart before upgrading the controller, as `charts/orka/README.md` describes. The Task CRD doesn't change. Budgets created after the controller starts apply without a restart.
- **Rolling back.** A controller without budget support leaves the CRD, budgets and ledgers in place but unread: Tasks are admitted as before, and the `orka.ai/monitor-role` label stays on monitor Tasks without effect.
- **Creating a budget** affects only the Tasks it selects. Starts it selects that are already queued or running are adopted before it admits anything (section 7), and only their usage after that is charged. Tasks not yet admitted are checked against it from then on.
- **Deleting a budget** stops it admitting or refusing anything, and Tasks that waited only for it are admitted. Its history stays in the ledger until it ages out or a live budget needs its place, so recreating it soon after doesn't reset its windows.
- **Label-based drain order** is off until the operator sets `--token-budget-drain-order`. Without the flag, budget queues use today's order function.
- **Monitors** skip creating a Task only while a budget that would select it wouldn't admit it and one of the monitor's Tasks is already waiting, so a monitor in a namespace without budgets behaves as today.
- **Phase 2.** Budgets without money limits or ceilings behave as in phase 1. A ceiling on a budget that selects agent Tasks fails those whose runtime doesn't advertise live usage, so it suits native Tasks until runtimes do. A phase-1 controller doesn't know money limits or ceilings, so it treats a budget that sets them as `UsageUnknown` and admits nothing that budget selects (section 7). Before rolling back past phase 2, remove them or roll forward again, as ADR 0048 requires for Agent ceilings. Phase 2 also adds the live-usage claim to `AgentRuntime`, whose capability claims an older controller decodes strictly (`decodeRuntimeJSON`), so one AgentRuntime that sets it would stop that controller's whole AgentRuntime list from decoding, as #1035 records for Agents. Phase 2 therefore lands after #1035's per-object failure covers AgentRuntimes; until then, rolling back past it also needs that claim removed from every AgentRuntime's spec and status. The live-usage capability is a new field in the `/v2/capabilities` response, with a matching `AgentRuntime` field, and the harness client rejects response fields it doesn't know (`internal/harness/v2/client.go`), so a runtime may advertise it only to controllers that understand it.

What this record amends:
- **ADR 0048** left dispatch unchanged. This record changes when a selected Task is bound and queued, or given a Job, only for Tasks a `TokenBudget` selects, and changes the order of a budget's queue only behind `--token-budget-drain-order`.
- **The queue order in `acp_task_queue.go`.** In budget queues with label order set, label order comes before the 5-minute promotion, and `--token-budget-drain-max-wait` is the starvation bound instead (section 6). The dispatcher's capacity queue is unchanged. No recorded decision covers the promotion, so none is superseded.
- **ADR 0064, "Prompt streams run in a leader-elected dispatcher, not reconcile".** Task reconciliation still only persists queued demand and the dispatcher still reserves capacity; for Tasks a budget selects, reconciliation admits against the budget before it persists that demand. The entry stands as recorded.
- **ADR 0063, "Task admission ledgers are controller-only".** A third controller-only ledger joins the two slot ledgers and is protected the same way. The entry stands as recorded.
- **ADR 0064, "Retry backoff keeps its slot".** Superseded for one case: a native Task that has finished its backoff and waits for a token budget gives up its namespace and child grants, and `taskAdmissionRetryPending` stops counting it (section 5). During the backoff, that entry and "Retry backoff takes durable grants" stand. "Held Tasks release grants in other scopes" now treats a budget as one more scope. When this record is accepted, ADR 0064's Status and its row in the index say it is partly superseded by 0079, as the ADR README asks; the entry's text stays as recorded.
- **ADR 0064, "Claimants are ordered oldest first in every scope".** It stands, and budgets follow its principle: all budgets in a namespace share one order (section 6). That order isn't the slot ledgers' creation order, but it can't form a cycle with theirs: no Task holds a slot while it waits for room in a budget, and a Task waiting for a slot isn't in a budget's queue.
- **ADR 0041 and ADR 0069, "Capacity waits are retryable and bounded by the Task deadline".** Both stand as recorded: budget waits use their own condition and reasons.
- **ADR 0041, parked turns.** Continuations still go through normal admission, as recorded. Budgets match them by their predecessor's effective labels (section 2).
- **The storage contract (ADR 0067)** is unchanged: no new obligation, no capability and no wire, so no revision bump.

## Consequences

- One Orka can run many repositories inside a fixed token budget, with work queuing in a predictable order rather than failing at a provider limit.
- A budget is only as accurate as the usage runtimes report, and only as trustworthy as the people who can edit what reports it. Until #1221 lands, budgets over agent Tasks run on estimates, and unreported usage is always charged at its estimate, in full against every unit, which can keep work queued longer than strictly needed.
- Configured estimates can be wrong. Too high delays work; too low lets a start overshoot, which the window then absorbs. The charge-to-estimate metric shows the error, and phase 2's ceiling bounds the overshoot.
- A start stays in a window from its admission until one window length after it settles, so windows err towards queueing for long starts.
- An agent Task waiting for runtime capacity holds its budget reservation, so room can sit reserved behind a full RuntimePool.
- A native Task can wait for a budget without a deadline, and a coordinator whose delegated children can't fit waits until its own deadline. A native Task with a Session holds the Session's lock while it waits, so the Session's other Tasks wait behind it, and so does chat on that Session, which refuses a turn while the Session has an active Task. A Task selected by two budgets that aren't nested, such as a per-monitor and a per-repository budget, can be overtaken in each while the other refuses it, and under steady demand in both it can wait indefinitely; an agent Task's deadline bounds that, and a native Task's doesn't (open question 6). A native retry or iteration that waits for a budget gives up its slots, so once admitted it may wait for a slot again.
- A Task that fits but then waits for a slot doesn't keep its room, so where slots are scarce smaller Tasks can take it first; and a person's Task larger than the headroom share can wait while other work keeps the window in use (open question 9).
- New surfaces in phase 1: one CRD with admin and viewer roles, one controller-only ledger Lease per namespace with budgets, a Task condition, a monitor label and skip reason, two controller flags, and five metrics.
- Out of scope: #159's routing, subtree allowances and escalation; preemption; model calls made outside Tasks, such as interactive chat; fair share; per-provider capacity holds; parking a Task when its window fills.
