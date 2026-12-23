# Check a checked Gateway adapter

An adapter for a [checked Gateway](checked-gateway-chat.md) must refuse any delivery that
lacks `orkaReplyGate: checked-v1`. The conformance CLI tests this with `--checked-replies`.

**The check sends real messages.** Run it only against a test instance of the adapter,
connected to a throwaway room. Never run it against a live room or an adapter that serves one.
It does not check who is in the room. You must [test that yourself](#test-membership-yourself).

## Prepare the fixture

You need:

- **A separate adapter instance** with its own endpoint, bearer token and receipt store.
  The check leaves receipts behind.
- **A private room you can throw away.** Everyone in it has agreed to take part, and its
  complete membership matches the adapter's pinned audience.
- **A test message in a thread in that room**, already received by this adapter and not yet
  answered. An adapter may reject a new reply to an event that already has a final one.

Write the routing values from that test message to a JSON file:

```json
{
  "accountId": "<test-account>",
  "contextId": "<throwaway-room>",
  "threadId": "<test-thread>",
  "replyTarget": "<test-reply-target>",
  "originatingEventId": "<test-event>"
}
```

Use only values you are authorized to read, and do not invent IDs to get past a refusal.
For a platform without threads, use the thread ID the adapter assigns to the conversation.
Keep the file private and delete it afterwards. It cannot contain message text, credentials,
delivery IDs or metadata, so it cannot supply the marker either.

## Run it

```bash
ORKA_GATEWAY_BEARER_TOKEN='<test outbound bearer token>' \
  go run ./cmd/orka-gateway-conformance \
  --endpoint https://test-adapter.example.com:8443 \
  --delivery-fixture /path/to/private-fixture.json \
  --checked-replies
```

Set `SSL_CERT_FILE` if the adapter uses a private CA. `--timeout` limits each request, and the
whole run gets four times that value. Raise it if membership checks are slow.

| Exit code | Meaning |
| --- | --- |
| 0 | Every probe passed |
| 1 | The adapter failed a probe or could not be reached |
| 2 | The command or fixture was invalid, and nothing was sent |

`--checked-replies` requires a fixture with a nonempty `threadId`. It cannot be combined with
`--reference-fixtures`, and the bundled reference adapter does not implement the checked contract.

## What it sends

The CLI checks health and capabilities first. It then sends marked requests with missing
and invalid credentials. Both must return HTTP 401. With valid credentials, it checks
two cases.

1. **A delivery without the marker**, under its own delivery ID. The adapter must refuse it.
2. **Deliveries with the marker**, under different IDs. The adapter must deliver them and
   return the original receipt for each duplicate. When the adapter supports interim messages,
   the last probe repeats the first interim message after the final reply. It must return
   the same receipt without posting again.

All use the fixed text `[Orka conformance check] No action required.`, apart from the
oversized-text probes. A conforming adapter posts one message, or three if it advertises
`interimDelivery`. An adapter that fails can post more, including the unmarked message or an
oversized one. That is why the room must be disposable.

Look in the room after every run, even when the check passes. The CLI sees only the
adapter's response, so it cannot detect an adapter that reports a refusal after posting.

Each run uses new delivery IDs. Running it again can post more messages, so do not put it in
a retry loop.

## What a pass proves

| Question | Answered by a pass? |
| --- | --- |
| Does the adapter report a refusal when the marker is missing? | Yes, for this route |
| Does it accept the marker and deliver to this route? | Yes, according to its response |
| Does a repeated delivery ID return the same receipt? | Yes, within this run |
| Did the adapter read the room's actual membership? | **No** |
| Does it refuse when a member is added, or when it cannot read the full list? | **No** |
| Does it check again before each retry? | **No** |
| Do receipts survive a restart or a lost platform response? | **No** |
| Does it verify the platform's signature on incoming events? | **No** |
| Does Orka refuse unsafe reply text or a stale route? | **No.** The CLI calls the adapter directly. |

`verifiedAudience: true` is the adapter's own claim. An adapter could advertise it, check the
marker, ignore membership entirely and still pass. A pass does not authorize production use.

## Test membership yourself

Use the same test instance and room. For each case, trigger a reply and confirm in the room
that nothing was posted:

- Add an unlisted person, guest or app before the question, then again while a reply is pending.
- Remove a listed member.
- Take away the adapter's permission to list members.
- Make the room public, if the platform allows it.
- Add a member after a send that the platform definitely rejected, then let the adapter retry.

Restore the pinned membership and confirm that a new question gets one reply. Then test
restarts and unknown outcomes with the [checked chat table](checked-gateway-chat.md#check-it).

## Test the CLI locally

These tests use a stub adapter on loopback. They need no Slack or Teams account, no
credentials and no cluster:

```bash
go test -count=1 ./cmd/orka-gateway-conformance -run '^TestCheckedReplies'
```
