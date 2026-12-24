# A recurring documentation reviewer

Run two hourly reviews, then ask a question in the same Session. This is the
first experiment in [ADR 0091](https://github.com/orka-agents/orka/blob/e68231cc977e28247f250cfc1585cb4acb6e888a/docs/adr/0091-teammates.md).
It uses an Agent and ordinary Tasks. Anyone allowed to read these Tasks or
the Session may see the conversation. Use public sample material in an
isolated test namespace. Keep private messages out of this example.

## Before you start

Use an existing Orka test installation with a configured Claude runtime,
model access, a working read-only workspace provider and permission to use
the Agent. Point kubectl and the authenticated Orka CLI at the same
installation. Run from this directory. You need jq to inspect the transcript.

1. Choose a public repository with a README and a contributor guide. Replace
   the example URL and commit SHA in **both** Task files with the same URL and
   full commit SHA. Pinning the input lets you compare reports across turns.
2. Adjust the model in `agent.yaml` if necessary. The runtime ceiling allows
   Read, Glob and Grep, forbids Bash and caps each turn at eight iterations.
3. Choose a fresh namespace watched by Orka or verify that the resource names
   and Session name below are unused. An existing Session can contain unrelated
   history. Do not reuse a Gateway Session.

## Collect two reports

```sh
NS=orka-test
kubectl -n "$NS" create -f agent.yaml
kubectl -n "$NS" create -f hourly.yaml
kubectl -n "$NS" get agents.core.orka.ai handbook-reader
```

The schedule starts suspended. When the Agent is ready, enable the schedule.
Each run consumes model quota. The controller creates a child Task on the hour
in UTC and skips overlapping runs. The first child can create `handbook-notes`.

```sh
kubectl -n "$NS" patch tasks.core.orka.ai handbook-hourly --type=merge -p '{"spec":{"suspend":false}}'
kubectl -n "$NS" get tasks.core.orka.ai -l orka.ai/parent-task=handbook-hourly -w
```

After two children succeed, stop watching with Ctrl-C. Pause the schedule
before asking the question. A pause prevents future runs. Let any active
child finish.

```sh
kubectl -n "$NS" patch tasks.core.orka.ai handbook-hourly --type=merge -p '{"spec":{"suspend":true}}'
for run in $(kubectl -n "$NS" get tasks.core.orka.ai -l orka.ai/parent-task=handbook-hourly --sort-by=.metadata.creationTimestamp -o jsonpath='{.items[*].metadata.name}'); do
  orka task result "$run" -n "$NS"
done
```

## Check continuity

Inspect the stored messages before and after the question. The transcript
field contains one JSON object per line. This view omits tool calls.

```sh
show_reports() {
  orka session get handbook-notes -n "$NS" -o json |
    jq -r '.transcript' |
    jq -c 'select(.role=="user" or .role=="assistant") | {order,role,content}'
}
show_reports
kubectl -n "$NS" create -f question.yaml
kubectl -n "$NS" get tasks.core.orka.ai handbook-question -w
```

After the question succeeds, stop watching and run the following commands.

```sh
orka task result handbook-question -n "$NS"
show_reports
```

Look for both scheduled prompts and their corresponding reports in order,
then the question and its answer in the same transcript. Compare the reports
with the child Task results. The question has `create: false` so a missing
Session fails instead of starting over. A model saying that it remembers a
report proves nothing. The transcript establishes stored history. To verify
the exact history sent on a fresh runtime, inspect the second prompt in a
controlled test fixture.

## Where the example stops

The pinned checkout shows the same files each hour. This example has no
monitor access, owner-only inbox, verified sender labels, cross-channel
routing, mid-turn messages, automatic handover or Teammate-wide stop switch.
The 50-message history window can omit older turns. A scheduled Task and a
manual Task have separate lifecycles. Neither publishes a report externally.

## Clean up

Once all runs have finished, delete only the resources created for this test.
Deleting the Session discards the conversation.

```sh
kubectl -n "$NS" delete -f question.yaml -f hourly.yaml
orka session delete handbook-notes -n "$NS"
kubectl -n "$NS" delete -f agent.yaml
```
