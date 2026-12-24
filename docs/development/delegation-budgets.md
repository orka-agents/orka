# Cap what a coordinator may delegate

A delegation budget limits how many child Tasks one coordinator Task may request with
`delegate_task`, and how many agent turns it may request for them in total. Orka reserves
from the budget before it creates each child and refuses a call that would exceed it.

Budgets are for ordinary `type: agent` Tasks on the built-in ACP runtimes: `codex`,
`claude`, `copilot` and `opencode`. A Task without `spec.delegationBudget` behaves as
before, with no delegation budget.

A budget only narrows. It does not enable coordination, offer `delegate_task`, allow an
Agent as a target or grant any Kubernetes permission. You still set those up yourself.

## The two fields

| Field | Who writes it | Meaning |
| --- | --- | --- |
| `spec.delegationBudget.maxChildTasks` | You, at creation | Child attempts allowed, at most 128 |
| `spec.delegationBudget.maxChildTurns` | You, at creation | Total `maxTurns` requested across those attempts, at most 128000 |
| `status.delegationUsage.childTasks` | Orka | Attempts charged so far |
| `status.delegationUsage.childTurns` | Orka | Requested turns charged so far |

Both limits are required when a budget is set. Either both are zero, or both are positive
with `maxChildTurns` at least `maxChildTasks`. A zero pair forbids delegation. Leaving the
budget out does not.

The budget cannot be added, changed or removed after creation. To use different limits,
create a new Task. Usage is absent until the first charge, then only increases.

## What is eligible

| | Requirement |
| --- | --- |
| Parent Task | `type: agent`, no `schedule`, built-in runtime, not autonomous |
| Child Agent | `runtime.type` set to a built-in runtime. Native `ai` Agents and `runtimeRef` Agents are refused. |
| Each `delegate_task` call | An explicit `maxTurns` from 1 to 1000, and no `auto_retry` |
| Child Task | Created by Orka with a zero budget, so it cannot delegate further |

A budgeted Task, parent or child, can create Tasks only through `delegate_task`, and a
child's zero budget rules that out too. Keep `park_until` and `run_validation` out of its
tool list: parking continues work in a new Task, and validation creates one. Orka also
refuses `delegate_task` for a budgeted Task when the call does not come through the ACP
tool broker.

Two existing runtime limits also apply. Built-in runtimes reject Tasks bound to a
transaction token, and they reject `prior_task`.

## Example: two or three reviews, one summary

The coordinator splits a read-only review between up to three children, checks their
findings against the same commit and returns one summary. It needs a working
[built-in runtime](../../website/docs/concepts/agent-runtimes.md).

### 1. Approve the delegation

Whoever owns these Agents approves the delegation by writing it down in three places:
`coordination.enabled`, the `allowedAgents` list, and `delegate_task` in the tool list.
Replace the model with one your provider serves, then apply:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Agent
metadata:
  name: area-reviewer
  namespace: orka-system
spec:
  model:
    name: example-model
  systemPrompt:
    inline: |
      Review only the area you are given. Do not modify files. For each finding,
      give the file, the line and the evidence. Say so if you find nothing.
  runtime:
    type: claude
    defaultMaxTurns: 15
    defaultAllowBash: false
    defaultAllowedTools: [Read, Grep, Glob]
    ceiling:
      allowBash: false
      maxTurns: 15
      allowedTools: [Read, Grep, Glob]
---
apiVersion: core.orka.ai/v1alpha1
kind: Agent
metadata:
  name: review-coordinator
  namespace: orka-system
spec:
  model:
    name: example-model
  systemPrompt:
    inline: |
      Delegate with delegate_task and collect results with wait_for_tasks.
      Set maxTurns on every delegate_task call and never set auto_retry.
      Every call can use up budget, even if it fails. If a call returns an error,
      do not repeat it. Continue with the children you already have.
      Children report claims, not facts. Check each finding in your own checkout
      before you include it.
  runtime:
    type: claude
    defaultMaxTurns: 40
    defaultAllowBash: false
    defaultAllowedTools: [Read, Grep, Glob, delegate_task, wait_for_tasks]
    ceiling:
      allowBash: false
      maxTurns: 40
      allowedTools: [Read, Grep, Glob, delegate_task, wait_for_tasks]
  coordination:
    enabled: true
    maxDepth: 1
    maxConcurrentChildren: 3
    allowedAgents:
      - name: area-reviewer
```

Do not add `approvalRequiredTools`. Built-in runtimes reject Agents that set it, so there is
no per-call approval prompt here. The Agent configuration is the approval.

### 2. Create the budgeted Task

Use a full commit SHA so that every reader sees the same files:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Task
metadata:
  name: review-auth
  namespace: orka-system
spec:
  type: agent
  agentRef:
    name: review-coordinator
  delegationBudget:
    maxChildTasks: 4
    maxChildTurns: 60
  workspace:
    intent: read
    gitRepo: https://github.com/example/project.git
    ref: 0123456789abcdef0123456789abcdef01234567
  agentRuntime:
    maxTurns: 40
  timeout: 45m
  prompt: |
    Review the authentication code for missing permission checks.

    Delegate session handling, token validation and the admin API to
    area-reviewer, one child each. For every child set maxTurns to 15, timeout
    to 10m, and workspace to intent read,
    gitRepo https://github.com/example/project.git and
    ref 0123456789abcdef0123456789abcdef01234567.

    Wait for all of them. Open the cited lines yourself and drop findings you
    cannot confirm. Finish with one summary: confirmed findings, rejected
    findings with the reason, and any area with no usable result.
```

Save it as `review-auth.yaml`, create it, then check that the budget was stored:

```bash
kubectl apply --dry-run=server -f review-auth.yaml
kubectl apply -f review-auth.yaml
kubectl -n orka-system get task review-auth -o jsonpath='{.spec.delegationBudget}{"\n"}'
```

If the last command prints an empty line, cancel the Task. It is running without a budget,
usually because the CRD is older than the controller or the client dropped the field. In a
REST request, put `delegationBudget` inside `spec`.

One of the coordinator's calls looks like this:

```json
{
  "agent": "area-reviewer",
  "prompt": "Review token validation for missing permission checks.",
  "maxTurns": 15,
  "timeout": "10m",
  "workspace": {
    "intent": "read",
    "gitRepo": "https://github.com/example/project.git",
    "ref": "0123456789abcdef0123456789abcdef01234567"
  }
}
```

It charges 1 child and 15 turns. For a private repository, name a read-only Secret in the
parent's `workspace.readCredentialRef` and in each call. If a call omits it, Orka looks for a
conventionally named Git Secret in the child's namespace.

### 3. Read the one result

```bash
orka task wait review-auth --timeout 45m
orka task result review-auth
```

`wait_for_tasks` returns the children's results to the coordinator, which writes the only
summary. The model does the checking, so read the summary as a review and not as proof.
Results stay on the Tasks. Setting a budget does not post to chat, open a pull request or
notify anyone.

## Choose the limits

Start from the work, then add spare attempts:

- `maxChildTasks` = children you expect + spare attempts
- `maxChildTurns` = `maxChildTasks` × the largest `maxTurns` you expect per child

The example plans for 3 children and 1 spare attempt at 15 turns each, which gives 4 and 60.
Whichever limit is reached first stops delegation. With 60 turns, two children at 30 turns
use up the budget even though two attempts remain.

Also check:

- **The child's ceiling.** Set `runtime.ceiling.maxTurns` on the child Agent at or above the
  `maxTurns` you ask for. A child over its ceiling can fail after it has been charged.
- **Concurrency.** `maxConcurrentChildren` limits how many children run at once, not how many
  are created. Waiting children are already charged.
- **Dispatch capacity.** A coordinator keeps its dispatch slot while it waits. The
  controller-wide default, `--acp-dispatch-max-concurrent-tasks`, is 4: one coordinator and
  three children fill it.

## Watch usage

```bash
kubectl -n orka-system get tasks -o json | jq -r '
  .items[] | select(.spec.delegationBudget != null)
  | [.metadata.name, (.status.phase // "Pending"),
     "\(.status.delegationUsage.childTasks // 0)/\(.spec.delegationBudget.maxChildTasks) tasks",
     "\(.status.delegationUsage.childTurns // 0)/\(.spec.delegationBudget.maxChildTurns) turns"]
  | @tsv'

orka task children review-auth
```

Children appear in the first list as `0/0`, because each one carries a zero budget.

Usage counts reservations, not work done:

- The charge is one attempt plus the requested `maxTurns`, made before Orka creates the
  child or exchanges a token for it.
- Nothing is refunded. A child that fails, is cancelled, is deleted or finishes early costs
  the same.
- Usage can be higher than the children you can see. If Orka charged the budget and creation
  then failed, or Orka could not confirm the charge, the count stays and no replacement is
  created.
- Usage never exceeds the limits.

## When delegation is refused

The coordinator sees only a general tool failure. Find the cause in the controller log
(the Deployment name below is the Helm default):

```bash
kubectl -n orka-system logs deploy/orka-controller --since=1h |
  grep 'ACP MCP broker' | grep review-auth
```

| Cause | What to do |
| --- | --- |
| Task rejected at creation | Set both limits. Use two zeros, or two positive values within the maximums with turns at least equal to tasks. Check that the Task is an unscheduled `type: agent` Task. |
| Update rejected | The budget is immutable. Create a new Task. |
| Budget exhausted | Let the coordinator finish with the children it has. For more work, create a new Task with a new budget. |
| `maxTurns` missing or out of range, or `auto_retry` set | Fix the coordinator's prompt. |
| Target not eligible | Use a child Agent with a built-in `runtime.type`. |
| Target not in `allowedAgents`, or depth exceeded | Change the coordinator Agent only if its owner agrees. A larger budget does not help. |
| Parent finished, cancelled or replaced | Nothing to fix. A Task that is no longer live cannot delegate. |
| Usage update conflicted | Orka retries conflicts itself. If it still fails, no child is created. |
| Usage update timed out or could not be verified | Orka stops before creating the child, and the charge may remain. Check usage and children before you start a new Task. |
| Child creation outcome unknown | The charge remains and the child may exist. Run `orka task children` before you repeat the work. |
| Child exists but failed | Read the child's status. Common causes are its ceiling, its workspace or its credentials. |

Do not edit `status.delegationUsage` to recover attempts. Validation rejects decreases and
removal.

To stop everything, cancel the parent. Its children are cancelled with it:

```bash
orka task cancel review-auth --reason "wrong scope"
```

## What a budget does not control

- **Cost.** It does not count tokens or money, and it is not a record of what a runtime used
  or billed. `maxTurns` is the limit requested for a child, not a measurement.
- **The coordinator itself.** Its own turns are limited by its own `agentRuntime.maxTurns`.
- **Other tools.** Shell, web, custom Tools and publication follow their own policies. A
  budgeted child with write intent and publication credentials can still publish, so keep
  children read-only unless they need more.
- **Other Tasks.** Each budget covers one Task. Anyone who can create Tasks can create
  another one, with a larger budget or none. Use RBAC and
  [Agent `use`](../../website/docs/concepts/security.md#agent-use) to control who can run the
  coordinator. No Agent setting makes a budget mandatory.
- **Access to child Agents.** Anyone who may run the coordinator can reach every Agent in its
  `allowedAgents` without separate `use` on them. Keep that list short.

Budgets do not apply to Teammates. [ADR 0091](https://github.com/orka-agents/orka/blob/e68231cc977e28247f250cfc1585cb4acb6e888a/docs/adr/0091-teammates.md) excludes coordination
tools and delegates from a Teammate's private turns, and a budget does not change that. Do not
use an Agent marked `orka.ai/teammate-only` as a coordinator or a child.

## Upgrade and roll back

**Upgrade.** Apply the new CRDs, then roll out the controller, as described in
[CRD update ordering](../../website/docs/operations/upgrading.md#the-one-thing-that-will-bite-you).
Create budgeted Tasks only after every controller Pod runs the new release. An older
controller does not enforce the field.

**Stop using budgets.** Removing `delegationBudget` from a manifest removes the limit; it does
not stop delegation. To stop delegation, remove `delegate_task` from the coordinator Agent's
tools, or create its Tasks with a zero budget.

**Roll back to a release without budgets.** The older controller would treat a budgeted Task,
including a zero-budget child, as having no limit. Before you start it:

1. Stop creating budgeted Tasks, and pause automation that applies their manifests.
2. Wait for running ones to finish, or cancel them. This must print nothing:

   ```bash
   kubectl get tasks.core.orka.ai -A -o json | jq -r '
     .items[] | select(.spec.delegationBudget != null)
     | select((.status.phase // "Pending") | IN("Succeeded", "Failed", "Cancelled") | not)
     | [.metadata.namespace, .metadata.name] | @tsv'
   ```

3. Remove `delegate_task` from coordinator Agents that you allowed only because their Tasks
   had budgets.
4. Export the finished Tasks if you need their usage. The older CRD drops both fields.
5. Follow the [upgrade guide](../../website/docs/operations/upgrading.md) for the release
   itself. The older release may have other rollback requirements.
