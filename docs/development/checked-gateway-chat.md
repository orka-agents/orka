# Run a checked room chat through a Gateway

A checked Gateway lets a small, fixed group talk to one ordinary Agent from a private
Slack or Teams room. Orka checks the route and the reply text. The adapter checks who is
in the room, on every incoming message and before every send.

Checking is opt-in. A Gateway without `spec.replyGate` works as before, and nothing
converts an existing Gateway. This guide builds on [Gateways](../../website/docs/guides/gateways.md),
which covers Secrets, TLS and bindings, and on the
[adapter protocol](gateway-protocol-v1.md).

## Is this the right path?

| You want | Use | Can people reply? | Who sees the history |
| --- | --- | --- | --- |
| A notice in a room when work finishes | A [Task webhook](../../website/docs/guides/task-webhooks.md) to a receiver you run | No. The notice opens no Session, and a reply under it goes nowhere. | Whoever can read the room |
| A shared conversation with an Agent | A checked Gateway, as described here | Yes, for senders on the allowlist | Everyone in the room, plus Orka operators with ledger access |
| A private conversation with one owner | A [Teammate](teammates.md) | Yes, through the API, CLI or MCP only | The owner |

A webhook receiver has its own rules for retries and destinations. The checks in this guide
do not cover it. If a room gets both notices and chat, the chat adapter must ignore
messages posted by apps, including its own. Otherwise a notice can start a turn.

**Do not connect a Teammate to a room.** Its inbox belongs to one person, and
[ADR 0091](https://github.com/orka-agents/orka/blob/e68231cc977e28247f250cfc1585cb4acb6e888a/docs/adr/0091-teammates.md) keeps it away from Gateways. Create a separate Agent
for the room, without the `orka.ai/teammate-only` annotation. Do not copy Teammate
messages into the room's prompts, and do not bridge the two with a script.

## Who checks what

| Check | Orka | Adapter |
| --- | --- | --- |
| Is this the expected caller? | Compares the inbound bearer token | Compares the outbound bearer token and verifies the platform's own request signature |
| Is this route still valid? | Matches the live binding, session mode, Agent and sender | Maps platform IDs to stable account, room, thread and sender IDs |
| Is the reply safe to post? | Accepts only bounded plain text with no detected secrets or broadcast mentions | Posts it as plain text, with mentions and link previews off |
| Is the audience right? | Requires the adapter to declare that it checks | Compares the room's **complete** current membership with a pinned list, on ingress and before each send attempt |
| Was this already sent? | Reuses one delivery ID for every attempt | Keeps a durable receipt for that ID and sends at most once |

Orka cannot see room membership. It trusts the adapter's `verifiedAudience` declaration,
so review the adapter and its configuration as carefully as the controller. A pinned
audience must list every member, including guests and apps, and it lives in the adapter's
configuration. The sender allowlist is a separate and usually smaller list: a person can
be allowed to read the room without being allowed to ask questions.

An adapter must refuse to send if membership differs from the pinned list, if it cannot
read the whole list, or if the room is no longer private.

### Both sides must agree

| `spec.replyGate` | Adapter advertises `verifiedAudience` | Result |
| --- | --- | --- |
| Omitted | No | Existing Gateway behavior |
| `Checked` | Yes | Can become ready |
| `Checked` | No | Not ready. No ingress and no sends. |
| Omitted | Yes | Not ready. No ingress and no sends. |

For a checked delivery, the controller adds `orkaReplyGate: checked-v1` to the request
metadata. The adapter must refuse a delivery that lacks it. The marker identifies the
contract. It does not replace the bearer token, and an event must never supply it.

## Before you start

- **An adapter that advertises `verifiedAudience`.** Do not assume that an existing Slack
  or Teams adapter does. Check its release notes and its capability response. Run a
  separate instance for the checked Gateway, because one instance cannot satisfy both modes.
- **Durable adapter storage.** Receipts must survive restarts and be shared by all replicas.
  Keep them longer than Orka can retry a delivery. An operator can retry a failed delivery
  for as long as its record exists, and terminal records last 30 days by default.
- **A private room with threads.** The example uses `thread` mode, which rejects an event
  with no `threadId`. The adapter must give the first message in a thread the same ID as
  its replies. For a group chat without threads, the adapter must supply the
  pinned conversation ID as the thread ID. The whole group then shares one history.
- **Stable IDs** for the account, room and each sender. Never use display names.
- **A namespace whose contents the room may see.** See
  [Choose the Agent carefully](#choose-the-agent-carefully).

## Example

The IDs below are synthetic. Replace `example-model` with a model your provider serves.
The Agent uses the built-in Claude runtime, so ACP must be enabled.

A cluster administrator creates the class. It accepts no event metadata.

```yaml
apiVersion: gateway.orka.ai/v1alpha1
kind: GatewayClass
metadata:
  name: checked-chat
spec:
  contractVersion: orka.gateway.v1
  category: chat
  capabilities:
    inboundText: true
    outboundText: true
    threads: true
    senderIdentity: true
    idempotentDelivery: true
    verifiedAudience: true
```

Create the two bearer Secrets as described in
[Create the bearer Secrets](../../website/docs/guides/gateways.md#2-create-the-bearer-secrets),
using the names below. The outbound Secret must name the exact endpoint,
`https://ops-chat-adapter.orka-system.svc:8443`. Then create the Agent and Gateway:

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Agent
metadata:
  name: ops-room-assistant
  namespace: orka-system
spec:
  model:
    name: example-model
  systemPrompt:
    inline: |
      Answer questions from a shared operations room in plain text.
      Keep each answer under 2000 characters. Say when you do not know.
      Everyone in the room reads your answer and the earlier messages in its thread.
  runtime:
    type: claude
    contractVersion: orka.harness.v2
    defaultMaxTurns: 10
    defaultAllowBash: false
    defaultAllowedTools: []
    ceiling:
      allowBash: false
      allowedTools: []
      maxTurns: 10
---
apiVersion: gateway.orka.ai/v1alpha1
kind: Gateway
metadata:
  name: ops-chat
  namespace: orka-system
spec:
  gatewayClassName: checked-chat
  replyGate: Checked
  adapter:
    serviceRef:
      name: ops-chat-adapter
      port: 8443
  inboundAuthRef:
    name: ops-chat-inbound
    key: token
  outboundAuthRef:
    name: ops-chat-outbound
    key: token
```

Create the binding last. It is what lets people in.

```yaml
apiVersion: gateway.orka.ai/v1alpha1
kind: GatewayBinding
metadata:
  name: ops-room
  namespace: orka-system
spec:
  gatewayRef:
    name: ops-chat
  agentRef:
    name: ops-room-assistant
  match:
    accountId: example-account
    contextId: private-ops-room
  senderPolicy:
    mode: allowlist
    allowedSenderIds:
      - member-1
      - member-2
  session:
    mode: thread
  taskDefaults:
    timeout: 10m
  activeTurnBehavior: queue
```

`member-1` and `member-2` share the history of each thread. Either can continue a question
the other asked. Use `thread-sender` to keep their model context apart, but remember that
both still see every reply in the room.

### Choose the Agent carefully

Anything the Agent can read, an allowed sender can ask it to post. Start with no tools, as
above, and add each one only if everyone in the room may see what it returns.

A **native AI Agent**, one without `spec.runtime`, is a riskier choice. In this release it
always receives [memory tools](../../website/docs/concepts/memory.md#worker-behavior), and
Orka loads namespace memories into its prompt. `search_transcript` can search ordinary
Sessions in the namespace. Setting `tools: []` does not turn these off. If you need a native
Agent, give the room its own installation in a namespace with no other people's Sessions
or memories.

### Grant access explicitly

Being in the room grants nothing in Orka, and Orka permissions do not add anyone to the room.

| Who | Needs |
| --- | --- |
| Person asking questions | An entry in `allowedSenderIds` and in the adapter's pinned audience |
| Person who only reads the room | An entry in the pinned audience |
| Operator who edits the route | Write access to `gateways` and `gatewaybindings`, plus `use` on the named Agent when [Agent use authorization](../../config/agent-use-policy/README.md) is on |
| Operator who inspects failures | The Gateway viewer role. It includes the ledgers, so grant it as access to message text. |
| Adapter's platform app | Only the permissions to read this room, list its members and post to it |

Turn on Agent use authorization so that write access to bindings is not enough to expose
an arbitrary Agent. Grant it by name:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: ops-room-agent-user
  namespace: orka-system
rules:
- apiGroups: [core.orka.ai]
  resources: [agents]
  resourceNames: [ops-room-assistant]
  verbs: [use]
```

Avoid `senderPolicy.mode: all`. With it, joining the room would be enough to run the Agent.

## Roll it out

Older controllers reject the `verifiedAudience` field, so the order matters.

1. Back up the database and cluster objects as described in
   [Backup and restore](../../website/docs/operations/gateways.md#backup-and-restore).
2. Apply the new CRDs, then upgrade every controller replica. Existing Gateways keep
   working without changes.
3. Deploy the checked adapter instance with its pinned audience. Keep its platform event
   subscription off.
4. Create the class, Secrets, Agent and Gateway. Wait for the Gateway to become ready, then
   confirm what it observed:

   ```bash
   kubectl -n orka-system wait --for=jsonpath='{.status.ready}'=true gateway/ops-chat --timeout=5m
   kubectl -n orka-system get gateway ops-chat \
     -o jsonpath='{.spec.replyGate}{" "}{.status.observedCapabilities.capabilities.verifiedAudience}{"\n"}'
   ```

   The second command must print `Checked true`.
5. Create the binding, turn on the subscription and run the [checks below](#check-it).

### Move a room from an existing Gateway

**Do not add `replyGate` to a Gateway that has work in progress.** Any change to a Gateway's
spec changes its generation. Orka then expires its queued events and dead-letters its
unsent replies. Create a new Gateway and drain the old one:

1. Stop new messages at the old adapter. Leave its delivery endpoint running, and leave the
   old Gateway and binding alone. Deleting or editing the binding expires queued messages.
2. Wait until both lists are empty:

   ```bash
   orka gateway events list --gateway '<old-gateway>' --state Accepted,Queued,Dispatching,TaskCreated
   orka gateway deliveries list --gateway '<old-gateway>' --state Pending,Sending,RetryScheduled
   ```

3. Resolve or accept every dead letter. Do not copy one to the new Gateway.
4. Delete the old binding, disconnect the old bot from the room, then turn on the new one.

The new Gateway starts with no history. Do not replay old events into it. Orka recognizes
duplicates per Gateway, so it would run them again.

### Keep one interactive path per room

Two Gateways do not know about each other. If both receive the same message, it runs twice
and the room gets two answers. For each room:

- connect one chat bot, through one Gateway and one adapter deployment;
- use one binding for each set of senders, with no overlap;
- remove any older bot, workflow or script that also answers messages;
- use a different room for testing.

### Roll back

Stop ingress at the checked adapter and drain as above. Delete the checked binding and
Gateway **before** restoring an older controller or CRD. An older CRD does not know
`replyGate`, so a retained object could lose the setting. Never point an unchecked Gateway
at the same room as a workaround.

## When a reply does not arrive

A checked reply must be nonempty, valid UTF-8 plain text of at most **3,000 bytes**.
Accented letters, emoji and many scripts use more than one byte per character. Orka does
not send text with control characters, a detected secret or a broadcast mention. These
detectors recognize patterns. They cannot tell whether ordinary prose is confidential.

Start with the ledger, because the room might show nothing:

```bash
orka gateway events list --gateway ops-chat --state Rejected,DeadLettered,Expired
orka gateway deliveries list --gateway ops-chat --state DeadLettered,Failed,Expired
```

| What happened | What to do |
| --- | --- |
| The reply was refused | Ask for a shorter answer or one without the flagged content. Retrying the same delivery sends the same text to the same check. |
| Room membership changed | Review the change. Remove the unexpected member, or update the pinned audience on purpose. Ask the question again. |
| The adapter could not read membership | Fix its access or wait for the platform. Nothing should have been sent. |
| The binding, Agent or sender changed | Expected. Queued work does not carry over to the new route. Ask again if the sender is still allowed. |
| The outcome is unknown | Follow the steps below. |

### Unknown outcomes stop

A platform can accept a message and then drop the connection before confirming it. The
adapter cannot tell whether the room saw the reply, so it must not send again.

The controller can call the adapter more than once with the same delivery ID
([ADR 0012](https://github.com/orka-agents/orka/blob/e68231cc977e28247f250cfc1585cb4acb6e888a/docs/adr/0012-gateway-inbox-outbox-semantics.md)). The adapter turns that into at
most one send:

1. Check the pinned audience.
2. Record the attempt durably, before contacting the platform.
3. Send once.
4. Record the result. If it is unknown, record that and return `nonRetryableError`.

A later call with the same ID returns the recorded result. If the adapter restarts between
steps 2 and 4, it must treat the outcome as unknown. It may return `retryableError` only
when it knows that the platform did not accept the message, and it must check the audience
again on the next attempt.

When an adapter returns a delivery error for a checked reply, Orka records
`adapter did not confirm checked delivery` in place of the adapter's free-form
message. Check the delivery state to see whether Orka will retry. The recorded
message alone cannot tell you whether the platform accepted the post.

A reply can be lost, but not posted twice. When an outcome is unknown, look in
the room. If the reply is missing, ask the question again as a new message.
`orka gateway deliveries retry` keeps the same ID, so it cannot force a second send. Never
delete a receipt or invent a new delivery ID. If the receipt store is lost, stop the
adapter and move the room to a new Gateway.

## Limits

| Limit | Value |
| --- | --- |
| Checked reply | 3,000 UTF-8 bytes, plain text |
| Incoming text | 64 KiB, or less if the platform or adapter sets a lower limit |
| Turns in progress per Session | 1. Later messages wait in order. |
| Waiting messages per Session | 100 by default |
| Event and delivery expiry | 24 hours by default |
| Delivery calls to the adapter | 10 by default, all with one ID and at most one send |
| Allowed senders per binding | 100 |

The example sends one final reply per question. Leave `interimDelivery` off in the adapter
at first. Progress messages use the same room and the same checks, and each one is another
send whose outcome could be unknown.

The audience check happens just before a send. It cannot recall a message, stop someone
joining a moment later, or hide earlier messages from a new member. Platform administrators,
exports and compliance tools can also read the room.

## Where messages are stored

A shared chat is not a private inbox. Expect message text in all of these places:

- **Orka's database** holds the Session transcript, events, deliveries and Task results.
  Generic Session and transcript search exclude Gateway Sessions, but anyone who can read
  the ledgers or the Gateway's Task results can read the text. A reply that was refused for
  the room might still be stored here.
- **Backups** of that database, for as long as you keep them.
- **The model provider**, which receives the question and recent thread history.
- **Slack or Teams**, under your workspace's or tenant's retention rules.

The Task resource does not contain the message text. It does include the sender ID and
display name. Finished records are kept for 30 days by default
(`--gateway-terminal-retention`), and small duplicate receipts last longer. Deleting a
message in Slack or Teams does not delete it from Orka, and cleanup in Orka does not delete
it from the room. Tell people this before you invite them.

The adapter should store IDs, digests and outcomes in its receipts, not message text.

## Check it

You can rehearse all of this without Slack, Teams or a hosted model. Use a disposable
cluster, a stub adapter with synthetic IDs, a fake platform endpoint and a test runtime.
Orka contains no Slack or Teams SDK and needs none of their credentials.

| Try this | Expect |
| --- | --- |
| Allowed sender asks, then follows up in the same thread | One reply to each, and the second uses the first |
| Same sender starts another thread | No history from the first thread |
| A room member who is not on the allowlist asks | `Rejected` event and no Task |
| Same event sent twice | One Task and one reply |
| Two allowed senders ask at once in one thread | Two turns in order, not in parallel |
| Extra member added before the question | Adapter refuses it. No event reaches Orka. |
| Extra member added while the Agent is working | No reply is sent |
| Extra member added between two send attempts | The second attempt is refused |
| Sender removed from the allowlist while queued | No Task and no reply |
| Reply of 3,000 bytes, then 3,001, including multibyte text | The first is sent and the second is not |
| Reply with a synthetic secret pattern or a broadcast mention | Nothing is sent |
| Platform accepts the message, then the connection drops | One message in the room, a dead letter, and no second send after a manual retry |
| Adapter restarts after recording an attempt | Unknown outcome and no send |
| `verifiedAudience` withdrawn | Gateway not ready. No ingress and no sends. |
| Delivery without `orkaReplyGate: checked-v1` | Adapter refuses it |

The [conformance CLI](../../website/docs/operations/gateways.md#upgrade-compatibility-and-version-skew)
sends real messages, so never aim it at the live room. Its delivery checks can pass on a
checked adapter only if your build of the CLI supports `verifiedAudience` and sends the
marker. It does not test audience changes or unknown outcomes.

Finish with one question in a private test room whose members have agreed to take part.
Repeat the audience and unknown-outcome checks after every adapter upgrade.

## Turn it off

To stop the chat at once, turn off the platform subscription and delete the binding. Queued
messages expire. Then check for replies that are still pending, and keep the Gateway and
adapter running until none remain. Remove the app from the room last. Keep the adapter's
receipts until Orka's delivery records have expired.
