# Wake a Teammate with an event signal

An event subscription lets one approved Kubernetes workload wake a
[Teammate](teammates.md) when something happens, instead of waiting for the next
scheduled check. The signal says only that a named subscription fired. It carries no
message, data or sender details, and the Teammate's reply stays in its owner's private
conversation.

Subscriptions are off unless you add one. Existing Teammates keep working as before.

## Before you start

- The Teammate is `Ready` and the controller runs with `--teammates-enabled`.
- The storage provider advertises `teammateEvents.v1` as well as `teammateInbox.v1`. The
  built-in SQLite provider does. A Teammate can be `Ready` without `teammateEvents.v1`,
  but every signal then returns 503.
- The charter says what to do when each subscription fires. The Teammate sees the
  subscription name and nothing else about the event.

The examples extend the `installation` Teammate from the
[setup guide](teammates.md#pin-the-charter-and-create-the-teammate).

## Approve a sender

A signal needs two separate approvals: an RBAC grant for the sender and a matching
subscription on the Teammate. Either one alone does nothing.

### 1. Grant the sender one permission

Use an ordinary ServiceAccount in the Teammate's namespace, with one account per sender.
The Teammate's own ServiceAccount, and any account marked `orka.ai/teammate-only`, is
refused. A cluster administrator applies:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: build-notifier
  namespace: orka-system
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: installation-event-sender
  namespace: orka-system
rules:
- apiGroups: [core.orka.ai]
  resources: [teammates/events]
  resourceNames: [installation]
  verbs: [create]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: installation-event-sender
  namespace: orka-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: installation-event-sender
subjects:
- kind: ServiceAccount
  name: build-notifier
  namespace: orka-system
```

Keep `resourceNames`. Without it, the account holds the permission for every Teammate in
the namespace. This grant does not let the sender read the Teammate, its status or its
messages. The Teammate admin and viewer roles do not include it.

### 2. Add the subscription

Add `events` under `spec.wake` in `teammate.yaml`, with an expiry you are willing to
review:

```yaml
  wake:
    events:
    - name: failed-builds
      source: builds.example.org
      type: build.failed
      serviceAccountName: build-notifier
      activeUntil: "2027-01-31T00:00:00Z"
```

| Field | Rule |
| --- | --- |
| `name` | Unique lowercase label of up to 63 characters, starting with a letter. The model reads it, so keep it plain and free of private details. |
| `source`, `type` | Exact lowercase DNS-style names of up to 253 characters. No wildcards. They are labels to match, not addresses to contact. |
| `serviceAccountName` | One account in the same namespace. |
| `activeUntil` | Required. Orka checks expiry before submission and storage checks it again when admitting a new wake. Orka sets no maximum, so choose a short period. |

A Teammate can have eight subscriptions, including expired ones. The same account,
source and type cannot appear twice.

Apply the whole file rather than a merge patch, which would replace the entire list.
Changing a subscription goes through the same admission checks as any other spec change:
you need `use` on the Agent and `impersonate` on the Teammate's ServiceAccount, the owner
must still be enrolled, and the charter digest must match.

## Send a signal

`POST /api/v1/teammates/:name/events` takes a Kubernetes ServiceAccount token and one
JSON object with exactly these five strings:

| Field | Value |
| --- | --- |
| `uid` | UID of the target Teammate. A signal cannot reach a later Teammate with the same name. |
| `source`, `type` | The exact values from the subscription. |
| `id` | A stable, opaque ID for this occurrence. Up to 128 visible ASCII characters with no spaces. |
| `time` | When the event happened, in RFC 3339 UTC. At most 5 minutes old and 30 seconds ahead. |

Any other field is refused, so a sender cannot attach text by mistake. OIDC sign-ins,
GitHub sessions and transaction tokens are refused too.

## Test with a synthetic signal

This runs a real turn. It uses one wake from the quota, calls the model and leaves an
entry in the owner's conversation.

1. As an administrator, check the grant. The first answer must be `yes` and the second
   `no`:

   ```bash
   kubectl -n orka-system auth can-i create teammates.core.orka.ai/installation \
     --subresource=events --as=system:serviceaccount:orka-system:build-notifier
   kubectl -n orka-system auth can-i get teammates.core.orka.ai/installation \
     --as=system:serviceaccount:orka-system:build-notifier
   ```

2. Read the UID:

   ```bash
   kubectl -n orka-system get teammate installation -o jsonpath='{.metadata.uid}'
   ```

3. Save this Job as `synthetic-signal.yaml`. Fill in the UID and an approved image that
   has `sh`, `date` and `curl` 7.55 or later. Use an HTTPS endpoint that routes to the
   Orka API and replace `api.example.org` with its certificate hostname. The image must
   trust its issuing CA. For a private CA, mount the CA bundle and pass its path to
   `curl --cacert`. Verify the certificate even for in-cluster senders. Do not send the
   ServiceAccount token directly to the plain HTTP Service.

   ```yaml
   apiVersion: batch/v1
   kind: Job
   metadata:
     name: synthetic-signal
     namespace: orka-system
   spec:
     backoffLimit: 0
     template:
       spec:
         serviceAccountName: build-notifier
         automountServiceAccountToken: true
         restartPolicy: Never
         securityContext:
           runAsNonRoot: true
           runAsUser: 65532
           seccompProfile: {type: RuntimeDefault}
         containers:
         - name: send
           image: registry.example.com/tools/curl@sha256:<digest>
           securityContext:
             allowPrivilegeEscalation: false
             readOnlyRootFilesystem: true
             capabilities: {drop: [ALL]}
           env:
           - {name: TEAMMATE_UID, value: "<teammate-uid>"}
           - {name: EVENT_ID, value: synthetic-1}
           command: [/bin/sh, -ec]
           args:
           - |
             now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
             body=$(printf '{"uid":"%s","source":"builds.example.org","type":"build.failed","id":"%s","time":"%s"}' \
               "$TEAMMATE_UID" "$EVENT_ID" "$now")
             printf 'Authorization: Bearer %s\n' "$(cat /var/run/secrets/kubernetes.io/serviceaccount/token)" |
               curl --silent --show-error --max-time 20 --header @- \
                 --header 'Content-Type: application/json' --data "$body" \
                 --write-out '\nHTTP %{http_code}\n' \
                 https://api.example.org/api/v1/teammates/installation/events
   ```

   Allow the Pod to reach the HTTPS endpoint if you use network policies.

4. Run it and read the status. The Job succeeds even when Orka refuses the signal, so
   check the log:

   ```bash
   kubectl apply -f synthetic-signal.yaml
   kubectl -n orka-system wait --for=condition=Complete job/synthetic-signal --timeout=2m
   kubectl -n orka-system logs job/synthetic-signal
   ```

5. Have the owner run `orka teammate messages installation --all`. They should see one
   `user / event` entry reading `Event subscription "failed-builds" fired. Follow your
   charter.`, then a reply with the same entry ID.

Delete the Job before each repeat, then try these cases:

| Change | Expected |
| --- | --- |
| Same `EVENT_ID` | 202 and no second entry |
| Different `type` in the body | 403 |
| An extra `message` field | 400 |
| A `time` from an hour ago | 400 |
| RoleBinding removed | 403 |

Delete the Job when you finish.

## Outcomes and retries

| Status | Meaning | Sender's next step |
| --- | --- | --- |
| 202, empty body | The signal is recorded, now or by an earlier attempt. The turn may not have run yet. | Stop. |
| 400 | The body is invalid, or the event is too old or too far ahead. | Fix the sender. Do not retry. |
| 401 | The token is not valid. | Reload the token. |
| 403 | The grant is missing, no active subscription matches, the account is not allowed, or there is no such Teammate. | Ask the operator. |
| 409 | The Teammate is suspended, not ready, being deleted or replaced, or the `id` was recorded under another subscription name. | Ask the operator. |
| 429 | Another wake is waiting, or a wake limit is reached. Nothing was recorded. | Retry the same signal with backoff. |
| 501 | Teammates are not enabled. | Ask the operator. |
| 503, timeout or dropped connection | The result is not confirmed. The signal may have been recorded. | Retry the same signal. Follow `Retry-After` if present. |

A retry sends the same five values. Stop once the event is 5 minutes old. Do not move
`time` forward to keep an old event alive. Orka keeps no queue of refused signals, so a
signal that is still refused by then is lost. Keep a regular schedule as well, so a later
check can catch what a lost signal would have reported.

If 503 persists, check that the storage provider advertises `teammateEvents.v1`.

### Replay

Orka recognizes a repeat by Teammate, `source`, `type` and `id`. A repeat gets 202 and
starts nothing, even after the turn finishes, the history rotates or the controller
restarts. The record lasts until the Teammate is deleted. The other checks still come
first, so a repeat sent while the Teammate is suspended or after the subscription expires
is refused.

If two accounts share a `source` and `type`, they also share IDs. Give each its own
`source` unless they report the same occurrences.

### Quotas

- Events and scheduled wakes share `maxTurnsPerHour` and `maxTurnsPerDay`, which allow at
  most 6 and 48. The windows roll. Owner messages have a separate limit.
- One wake can wait at a time, scheduled or event. Another can already be running.
- If an event is waiting when a scheduled wake is due, that scheduled wake is skipped, not
  delayed. Status reports that an earlier wake is waiting.
- Every new `id` counts as a wake. Group bursts in the sender.
- Events never change `lastWakeTime` or the schedule.

## Expire or revoke

| Action | Effect |
| --- | --- |
| Let `activeUntil` pass | New signals get 403. To renew, set a later time after reviewing the need. |
| Delete the RoleBinding | New signals get 403 from the next request. This is the quickest way to stop one sender. Check that no other binding grants the permission. |
| Remove the subscription | New signals get 403. The edit must pass admission, so do not rely on it when the owner, charter or another reference is broken. |
| Suspend the Teammate | New signals get 409, waiting wakes are dropped and active work is stopped. Resuming does not replay them. |
| Delete the ServiceAccount | Its tokens stop working. A new account with the same name cannot use them, but it does inherit the RoleBinding and subscription. Remove those too. |

The first three stop new signals only. A wake that is already waiting still runs. Suspend
the Teammate if it must not.

## Shared chat stays separate

An event signal is not a chat message. Orka does not copy a chat transcript into the
conversation, and it does not post the reply to a channel, ticket or webhook. Only the
owner can read it.

A chat relay is just another sender. It needs its own ServiceAccount, grant and
subscription, and can say only that something happened. Someone who triggers a signal from
a shared channel gets no access to the conversation and sees no answer there. Posting to
shared chat is separate work with its own approvals.

## Example outside software

A food bank has a cold room with a temperature sensor. When the room stays too warm, the
sensor service sends `source: coldroom.example.org` and `type: temperature.high`. The
subscription is named `cold-room-warm`.

The charter says: “When `cold-room-warm` fires, read the current temperatures, compare
them with the storage limits and tell me which shelves to check first.” The Teammate gets
the readings through a read-only Tool the operator approved. The signal contains no
reading, address or staff name. The manager finds the report in their private
conversation. An hourly schedule can catch a problem whose signal was lost.

This is not an alarm. Keep the sensor's own alert for anything urgent.

## Why it works this way

- **No payload.** Event text can contain private data or instructions aimed at the model.
  Orka writes the wake text itself, using only the name the operator chose. The Teammate
  looks up facts through its approved read-only access.
- **Two approvals.** RBAC says who may call. The subscription says which event counts and
  for how long. Neither implies the other.
- **One queue.** Events use the same private conversation, single turn and wake limits as
  the schedule, so a noisy sender cannot add unlimited work.
- **Distinct records.** An event is stored as an event from the controller. It cannot be
  mistaken for the owner's message or a scheduled check.

## Limitations

- The Teammate is not told the source, type, ID or time. Use separate subscriptions when
  it must tell events apart.
- There is no quota per subscription. One busy sender can use the whole wake budget and
  cause scheduled wakes to be skipped.
- A 202 confirms the record, not a finished turn or a correct answer. The sender gets no
  entry ID and cannot check progress.
- Teammate status does not report expired subscriptions, refused signals or missing
  `teammateEvents.v1` support. Monitor status codes in the sender.
- The sender and Orka need synchronized clocks.
- Senders in other namespaces are not supported.
- Anyone who can create Pods that use the ServiceAccount, or mint its tokens, can send its
  signals.
- Before downgrading to a controller without event support, stop the senders and let
  accepted events finish. Older controllers cannot replay an event as a verified input.
