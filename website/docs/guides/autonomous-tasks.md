---
sidebar_label: Autonomous tasks
slug: /autonomous-tasks
description: "Letting a coordinator agent plan, run, and re-plan on its own until a goal is met."
---

# Autonomous Task execution

Autonomous mode runs a native `type: ai` coordinator across multiple Jobs. The
coordinator delegates work, saves a plan, and continues from that plan in the
next iteration. ACP `type: agent` runtimes do not support
`coordination.autonomous`.

The [autonomous planning example](https://github.com/orka-agents/orka/tree/main/examples/autonomous-task) includes a
coordinator, planner, reviewer, and Task with complete setup instructions.

## Overview

When a task's agent has both `coordination.enabled: true` and `coordination.autonomous: true`, the controller runs a loop:

1. Creates a Job for the coordinator agent
2. The agent reads the current plan, delegates sub-tasks, and updates the plan
3. When the Job completes, the controller checks termination conditions
4. If not complete, it creates a new Job (next iteration) with the updated plan
5. Repeats until the goal is marked complete, the iteration limit is reached, or execution fails; suspension pauses the loop

## Configuration

Enable autonomous mode on an Agent's coordination config:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Agent
metadata:
  name: autonomous-coordinator
spec:
  providerRef:
    name: my-provider
  model:
    name: claude-opus-5
  coordination:
    enabled: true
    autonomous: true
    maxIterations: 20    # 0 = unlimited
    maxDepth: 3
    maxConcurrentChildren: 5
    allowedAgents:
      - name: coder
      - name: reviewer
```

Then create a task:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Task
metadata:
  name: build-feature
spec:
  type: ai
  agentRef:
    name: autonomous-coordinator
  prompt: "Implement a REST API with user authentication, CRUD operations, and tests"
```

## How it works

### Controller loop

The controller manages the autonomous loop at the Kubernetes level:

- Each iteration runs as a separate Job (resilient to pod crashes)
- Plan state is persisted in SQLite between iterations
- The task's `status.iteration` tracks the current iteration number
- Termination conditions are checked after each Job completes

### Plan state

The LLM manages its own plan using the `update_plan` tool:

```json
{
  "summary": "Completed auth module, starting CRUD endpoints",
  "progress_pct": 35,
  "goal_complete": false,
  "plan_document": "# Goal\nBuild REST API...\n\n# Completed\n- [x] Auth module\n..."
}
```

Plan state includes:
- **summary**: Human-readable progress description
- **progress_pct**: Estimated completion percentage (0-100)
- **goal_complete**: Whether the goal has been achieved
- **plan_document**: Freeform markdown plan managed by the LLM

### Termination conditions

The autonomous loop stops when any of these conditions are met:

1. **Goal complete**: The LLM calls `update_plan` with `goal_complete: true`
2. **Max iterations**: The configured `maxIterations` limit is reached
3. **Pause**: The task's `suspend` field is set to `true`; the current iteration completes and the Task waits for resume
4. **Timeout**: The per-iteration timeout is exceeded (fails the task)

Reaching `maxIterations` also gives the Task a `Succeeded` phase. The Task status
message distinguishes `goal complete` from `reached max iterations`. Check the
final result's deliverable as well as the phase.

## Monitoring

### Task status

The task status shows the current iteration:

```yaml
status:
  phase: Running
  iteration: 5
  message: "autonomous iteration 5"
```

### Plan API

View the current plan state while the Task is running. Completion deletes this
working state, so the coordinator must include its deliverable in its final
result. Read that result through `GET /api/v1/tasks/<task-name>/result` after
completion.

```bash
# Via API
curl -H "Authorization: Bearer $TOKEN" \
  $CONTROLLER_URL/api/v1/tasks/build-feature/plan
```

Response:
```json
{
  "TaskName": "build-feature",
  "Namespace": "orka-system",
  "Iteration": 5,
  "Summary": "Completed auth and CRUD, working on tests",
  "ProgressPct": 70,
  "GoalComplete": false,
  "PlanDocument": "# Goal\n..."
}
```

### Pausing and resuming

Suspend an autonomous task:

```bash
kubectl -n orka-system patch task build-feature --type=merge -p '{"spec":{"suspend":true}}'
```

The current iteration will complete, then the task will stop.

## Human approvals

An autonomous agent can run for many iterations without a human in the loop.
For the steps that should not happen unattended — deploying, spending money,
touching production — Orka supports **approval gates**: the task parks itself
and waits for a person to decide.

Two things create an approval:

- **Tool gating.** List Custom Tool names in
  `spec.coordination.approvalRequiredTools` on the Agent. When the agent calls
  one of those tools, the task parks before the tool executes. Only Custom
  Tool CRDs can be gated; built-in tools are rejected by validation.
- **The agent asking.** In autonomous mode the `request_approval` tool is
  auto-injected, so an agent can park its own task when its instructions tell
  it to seek sign-off.

```yaml
spec:
  coordination:
    enabled: true
    autonomous: true
    approvalRequiredTools:
      - deploy-to-production   # a Custom Tool CRD name
```

While parked, the task stays in a waiting state and the loop does not advance.
Decide from the CLI:

```bash
orka task approvals '<task>'                  # list pending approvals with IDs
orka task approve '<task>' '<approvalID>'
orka task decline '<task>' '<approvalID>'
```

or from the dashboard: the task detail page has an **Approvals** tab with
Approve and Decline buttons. Approving lets the gated tool call proceed;
declining returns the refusal to the agent, which continues the loop and can
choose another course.

One timing note: approvals are derived from the task's execution event stream,
so a decision issued in the same instant the task parks can briefly return
`approval not found`. Re-run the command a moment later.

## Environment variables

These environment variables are injected into autonomous worker pods:

| Variable | Description |
|----------|-------------|
| `ORKA_AUTONOMOUS_MODE` | Set to `true` for autonomous tasks |
| `ORKA_AUTONOMOUS_ITERATION` | Current iteration number (0-based) |
| `ORKA_AUTONOMOUS_MAX_ITERATIONS` | Max iterations limit (if configured) |

## Tools

### update_plan

Available to autonomous coordinators for managing plan state:

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `summary` | string | Yes | Brief progress summary |
| `progress_pct` | integer | No | Progress percentage (0-100) |
| `goal_complete` | boolean | No | Whether the goal is complete |
| `plan_document` | string | Yes | Full markdown plan document |

## Limitations

- Plan state is stored per-task in SQLite (not shared between tasks)
- Each iteration starts with a fresh LLM context (only plan state carries over)
- Code artifacts must be persisted via git (using workspace/pushBranch)
- Per-iteration timeout applies, not total duration timeout
