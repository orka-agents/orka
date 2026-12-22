---
description: "Send private messages to a Teammate, read its replies, and suspend or resume it from the orka CLI."
---

# Use a Teammate from the CLI

A Teammate has one owner and one private conversation. The `orka teammate`
commands need a server that runs with `--teammates-enabled`.

| Command | Who can use it |
| --- | --- |
| `orka teammate send`, `orka teammate messages` | The enrolled owner, signed in as a person |
| `orka teammate status` | The owner, or a Kubernetes identity allowed to get the Teammate |
| `orka teammate suspend`, `orka teammate resume` | The owner, or a Kubernetes identity allowed to update the Teammate |

Transaction tokens are refused on every Teammate route, so do not pass
`--txn-token` or `--txn-token-file`.

## Send a message

The message comes from stdin, never from an argument, because other users on the
machine can often see process arguments:

```bash
orka teammate send installation < question.txt
```

Without a pipe or file, type the message and end it with Ctrl-D on a new line.
A credential flag such as `--token-file -` cannot read stdin at the same time.

One trailing line break is removed. The CLI refuses empty messages, text that is
not UTF-8, and messages over 128 KiB. The server counts the header it adds
towards the same limit, so a message just under it can still be refused.

The command prints a receipt with an entry ID and a state. It does not wait for
the answer.

### Retry safely

If the connection drops or the server fails, the message may already be
accepted. The error then prints a command with `--uid` and `--idempotency-key`.
Run that command with exactly the same message. The Teammate receives it once,
and you get the original receipt.

`--uid` keeps a retry from reaching a different Teammate that was created later
under the same name, so `--idempotency-key` requires it. Without these flags,
each `send` is a new message.

## Read the conversation

```bash
orka teammate messages installation --all
```

Messages are shown oldest first. A reply has the same entry ID as the message it
answers. Without `--all` the command shows one page and prints the `--after`
cursor for the next one on standard error. Use `--limit` to set the page size.

If a cursor is older than the retained history, the server answers HTTP 410.
Run the command without `--after` to start at the oldest retained message.

`-o json` and `-o yaml` print `messages` and `next`. They contain the private
text, so take care where you store the output.

## Check, suspend, and resume

```bash
orka teammate status installation
orka teammate suspend installation
orka teammate resume installation
```

`status` never shows message text. `suspend` returns when the request is
recorded. Suspension is complete when `status` shows the `Suspended` condition
as `True`. `resume` accepts new work but does not replay cancelled messages or
missed schedules.

Besides the UID and conditions, `status` shows:

| Field | Meaning |
| --- | --- |
| `queued` | Entries waiting for a turn, both messages and scheduled wakes |
| `activeEntryID` | The entry whose turn is running. It matches the entry ID in the `send` receipt |
| `lastWakeTime` | The scheduled time of the latest wake that was queued |
| `epoch` | The current part of the conversation. It increases when the history rotates |
| `agentUID`, `serviceAccountUID` | The Agent and ServiceAccount reserved for this Teammate |
| `claimGeneration`, `stopGeneration` | Counters for the reservation and for suspend requests |
| `observedGeneration` | The latest version of the Teammate's settings that the status reflects |

`activeEntryID`, `lastWakeTime`, `agentUID` and `serviceAccountUID` are left out
when they have no value. Status is a recent snapshot, so a message you just sent
may not be counted yet. It never shows the owner's identity.

## Errors

For Teammate requests the CLI prints its own explanation for each HTTP status
instead of the server's response body, because a response can contain private
text. It also does not follow redirects, so a message is sent only to the server
you selected.
