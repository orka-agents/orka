# Teammate rooms

This is a proposal and a local integration for testing. Keep production rooms
off until the release gates below pass. [ADR 0091](../adr/0091-teammates.md)
still governs production use. No part of the private inbox is a gateway.

## What a member can do

Mention the bot in the configured conversation. The adapter validates the sender
and roster and submits a text event with a reply target and thread. A separate
room Agent answers through `reply_in_conversation`. For example, a member can
ask for an explanation and follow up in the same thread. The Agent cannot look
up an owner's private messages, run commands or approve work. It has no private
charter, repository credentials, shell or workspace. The owner is an ordinary
sender here. Use a distinct display name and a public room prompt.

Slack and Teams are separate adapters. Slack uses the parent thread. The Teams
group chat is its own thread. The adapter is responsible for mention filtering,
complete membership checks at intake and every attempted send, safe rendering,
and durable idempotency. A direct call from a trusted adapter is treated as an
intentional invocation. Orka does not poll chat, review unrelated posts or use
a model to decide when to wake up.

## Test setup

1. Upgrade all writers and the storage provider. This branch needs contract
   revision 22, wire revision 16 and SQLite schema 13. Do not run mixed writers.
2. Enable Gateways and Teammates. Enroll the owner. Wait for the private
   Teammate to hold its claim. Use the live claim generations, never the
   Teammate status as a grant.
3. Create a dedicated Gateway with `spec.replyGate: TeammateRoom`. Require
   verified audience, threads, sender identity, idempotence and interim delivery.
   Create one GatewayBinding for the exact account and conversation with
   `spec.explicitRepliesOnly: true`, an explicit sender allowlist, thread
   Sessions and no automatic retries. Do not reuse the Gateway for other rooms.
4. Bind a separate ordinary Agent. Use the built-in Claude harness v2 runtime.
   Select a model explicitly. Set both default and ceiling tool lists to just `reply_in_conversation`.
   Disable Bash in both places. Give the Agent inline instructions to use the
   tool once for its public answer. The runtime must prove that hosted tools
   are disabled. Other runtimes need an equivalent check before use.
5. Mount a Secret directory with three text files. Set `agent-configuration`
   to `public` only after reviewing the room prompt. Supply one forbidden term
   per line in `denied-terms` and one Go regular expression per line in
   `identifier-patterns`. Both lists must be populated. Pass this directory
   to `--teammate-room-policy-dir`. Keep actual terms out of source and logs.
6. Mount the reviewed array of links read-only. Pass its path to
   `--teammate-room-links-file`. Each resource may occur once. All replicas
   need the same files. Stop ingress and drain before replacing either file.
   Both are read at startup. Example values below are synthetic.

```json
[
  {
    "Namespace": "orka-system",
    "GatewayName": "ops-chat", "GatewayUID": "gateway-uid", "GatewayGeneration": 1,
    "BindingName": "ops-room", "BindingUID": "binding-uid", "BindingGeneration": 1,
    "AgentName": "ops-room-assistant", "AgentUID": "agent-uid", "AgentGeneration": 1,
    "TeammateName": "installation", "TeammateUID": "teammate-uid", "TeammateGeneration": 3,
    "ClaimGeneration": 2, "StopGeneration": 1
  }
]
```

## Delivery and recovery

The event records the link digest and explicit-reply decision. Room Sessions
include the digest. Room runtime pools are separate from ordinary pools and
private Teammate pools. Orka checks the claim and live identities at intake,
dispatch, execution binding, prompt submission and resubmission, and before
each reply attempt. SQLite admits two pending turns and twelve turns per five
minutes per sender and room, subject to event retention. Duplicate deliveries
of the same event do not use a new slot.

A successful turn with no explicit post is silent. The Session gets a fixed
completion marker and is released. The raw Task result is still a Task record.
Delivery records are authoritative for intentional posts. Preserve the same
delivery ID on retry. An unconfirmed delivery is never proof of a post.
Failure notices use fixed text and must pass delivery checks.

Use `orka_gateway_room_reply_refusals_total` to spot content checks that
refuse room replies before enqueue. It counts checks, including repeated
attempts. It has no labels, message text or refusal reasons. The counter
cannot establish what happened to any individual reply.

In the SQLite follow-up, a fresh turn reading history through its own gateway
input can also see confirmed explicit messages for earlier turns in the same
Session with the same nonempty room grant digest. Ordinary explicit reply
bindings are excluded. The reader uses receipts from the same database snapshot.
It excludes unconfirmed messages, the current turn and raw Task results. It
keeps the terminal marker and applies the message limit after including the
posts. The canonical transcript and unbounded Session reads stay unchanged.
Once retention removes the delivery records, those messages leave the
bootstrap view. External storage adapters still need equivalent behavior and
conformance checks before enabling this feature in production.

The dispatcher scales an idle, dedicated room pool to zero after one
idle interval. A resident Session alone does not keep the pool running.
It deletes the pool after two idle intervals once the current generation
reports a completed drain and no live instance or work remains. A later
turn creates a fresh pool. Shared pools retain their existing lifecycle.

On suspension, claim replacement, owner removal or route drift, withhold
outgoing messages. Orka requests cancellation of the matching running Task.
Observe termination separately. A final read cannot retract a prompt or
message already handed to another process. A temporary read error blocks
the operation without declaring permanent revocation.

Treat every roster change as a new deployment with a fresh Gateway, endpoint,
credentials, Binding and grant. Never replay events across deployments. Discard
grants after a restore. Removing one replica's mounted file does not revoke
a grant held by another replica. Suspend first, verify that work has stopped
and drain the old replicas. Keep adapters disabled during rollback.

## Release gates

- Resolve the command and disclosure prerequisites in [#1660](https://github.com/orka-agents/orka/issues/1660)
  and [#1658](https://github.com/orka-agents/orka/issues/1658), or obtain a
  reviewed ADR amendment that separates room chat from forge commands.
- Verify [#1840](https://github.com/orka-agents/orka/issues/1840) across the
  supported storage and adapter combinations, including audience drift after
  timeout, and [#1243](https://github.com/orka-agents/orka/issues/1243) after restart.
- Verify end-to-end model execution, provider delivery and resource cleanup,
  including stopped pools, old grants, concurrent controllers and revocation
  during an active turn. Review retention costs per thread. An adapter fixture
  does not establish tenant consent or production readiness.

The checked adapter conformance run exercises the protocol and reply stamp.
Verify membership changes separately against each provider. An active
controller without a matching grant can request cancellation even if another
replica still has that grant. Keep replica configuration consistent throughout
rollout and rollback.
