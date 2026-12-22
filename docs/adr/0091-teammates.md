# 91. Give each Teammate one owner and a private conversation

Date: 2026-12-13

## Status

Proposed. This covers the private inbox in [#1662](https://github.com/orka-agents/orka/issues/1662),
part of [#1664](https://github.com/orka-agents/orka/issues/1664). It leaves authority to act
on someone else's behalf to a separate decision.

## Context

At 09:00 the installation Teammate checks two RepositoryMonitors and leaves a report.
At 09:12 its owner asks, “Which of those failures started after the deployment?”
Orka accepts the question, then the controller restarts before the owner sees a receipt.
The owner retries. They should find one question, one answer or a visible interruption,
and the original report. No reviewer, chat room or delivery adapter should receive a copy.

An Agent defines how to answer. A Task describes one run. Neither tells Orka who can
read yesterday's answer or whether the retry is a new question. An experiment on kind
combined an Agent, an hourly scheduled Task and a Session continued from the CLI.
It preserved history, but a Gateway binding could not share that Session, replay lost
sender provenance, and there was no single pause control. A Task naming a Gateway
Session could retry until its deadline. Giving the runtime an Orka credential to
fetch more context would also put that credential in the process reading repository text.

## Decision

Add a namespaced `Teammate` behind `--teammates-enabled`, off by default.
Each has one verified human owner and one ordered conversation. It wakes on a message
or a schedule, reads within a declared scope and leaves a local reply. A person retrieves
that reply. There is no outbound delivery.

| Question | Authority | What survives a restart |
| --- | --- | --- |
| Who can read or send? | Verified identity against immutable `spec.owner` | Issuer and subject on the Teammate |
| Which controller may run a turn? | Current controller fence, exclusive resource claim and entry claim | Claim generations, entry ID and exact Task UID |
| Which history belongs here? | Namespace and full Teammate UID | Private conversation, ordered messages and epochs |
| Did this request finish? | Committed inbox receipt | Original message ID and terminal outcome |

Names locate objects. They never prove ownership. Status is a projection of these
decisions and cannot authorize a read, claim or write.

### Resource and ownership

An administrator provisions the Agent, ServiceAccount, charter and purview references.
The controller creates only turn Tasks and private records. The following example
shows the proposed API. The charter digest must match the referenced bytes.

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Teammate
metadata:
  name: installation
spec:
  displayName: Installation teammate
  owner:
    issuer: https://login.example.org
    subject: "4127"
    username: alex
  agentRef:
    name: installation-reader
  serviceAccountName: installation-reader
  charter:
    configMapRef: {name: installation-charter, key: charter.md}
    digest: "sha256:<digest>"
  purview:
    monitors: [project, platform]
    tools: [cluster-status]
    turnWorkspace: {monitor: project}
  channels:
    maxMessagesPerSenderPerHour: 30
  wake:
    schedule: "0 * * * *"
    timeZone: UTC
    maxTurnsPerHour: 6
    maxTurnsPerDay: 48
    turnTimeout: 15m
  continuity:
    rotateAtMessages: 40
    maxAge: 168h
    retainEpochs: 4
  suspend: false
```

#### Who qualifies as an owner

An issuer and subject identify a principal. A workload can have both.
[Orka's OIDC subject filter](../../internal/api/oidc.go) permits wildcard matches,
so passing it alone cannot establish that the account belongs to a person.
A username is for display only.

Require two independent checks before granting owner access.

1. The installation administrator enrolls exact, non-reassignable issuer and
   subject pairs verified as personal accounts in the identity directory.
   No wildcard or self-enrollment through `spec.owner`. Check this registry
   at Teammate admission, before each owner operation and before each turn,
   including scheduled wakes. Missing or revoked enrollment blocks access and
   new turns. The administrator can still suspend or retire the object.
2. For every owner request require a verified personal sign-in. Configure the
   trusted issuer and audience with an issuer-controlled signed claim and exact
   value that the issuer guarantees only for personal sign-ins. The verifier
   must carry this decision into the authenticated request context. Deny absent,
   ambiguous or mismatched evidence, including a client-credentials grant, before
   comparing identity with `spec.owner`. No fallback to an email, group, subject
   pattern or caller-supplied field. An issuer without that guarantee cannot
   provide owner access. Apply this rule to turn Task routes and approvals too.

GitHub sign-in can qualify once [ADR 0090](https://github.com/orka-agents/orka/pull/1764)
supplies equivalent personal sign-in evidence and an enrolled numeric subject.
Changing owners requires a new
object with empty history. An otherwise matching identity using a context token still
carries transaction restrictions that cannot be reconstructed tomorrow
([ADR 0011](0011-vendor-neutral-transaction-and-outbound-access.md)). Reject that
authentication method even when both identity fields match. A Kubernetes token
never establishes personal ownership.

Ship admin and viewer roles and leave Teammates out of the API editor role. Admission
requires `impersonate` on the named ServiceAccount and `use` on the Agent, even when
general Agent use enforcement is disabled. Check on creation and spec updates.
Allow a controller update changing only `spec.suspend` after route authorization.
A stop or deletion never depends on the continued eligibility of the owner.
Make the owner, Agent and ServiceAccount references immutable.
Protect status and turn provenance against writes by anyone except the controller. Refuse an unresolved
reference, a changed UID or a charter digest mismatch before dispatch.

#### Exclusive use without taking over live work

Two lists separated by a status update cannot reserve an Agent. Two controllers can
both see an empty list. A producer can also pass admission before the first list and
become visible after the second. We therefore separate dedication from acquisition.

1. **Dedicate at creation.** An administrator explicitly marks a fresh Agent and
   ServiceAccount with `orka.ai/teammate-only: "true"` at creation. Admission
   prevents adding or removing the mark later. Install the guards before accepting
   the annotation on either kind. Before enabling these guards, inventory any
   preexisting marks and block activation until those objects are replaced.
   Naming an ordinary Agent or account reports `InUse` and leaves existing
   users alone. Operators can copy the persona to a dedicated Agent without moving any history or interrupting a scan.
2. **Check existing references.** Before acquiring and again before activating,
   read the API server directly. Include nonterminal Tasks, scheduled parents,
   RepositoryMonitors, GatewayBindings and every [RepositoryScan Agent reference](../../api/v1alpha1/repositoryscan_types.go)
   (analysis, scout, validation and patch, including defaults). Resolve names and
   namespaces as dispatch does. An idle producer counts. An incomplete read blocks
   activation. Reject new ordinary references and updates introducing them to a
   dedicated Agent. Recheck dedication and UID at binding and before each prompt,
   including for delayed writes and admission bypass. An old reference cannot
   inherit a replacement Agent's identity.
3. **Acquire the pair.** In one fenced `teammateInbox.v1` transaction, reserve both
   resource UIDs for the Teammate UID in `Pending`. Enforce separate uniqueness
   constraints on each resource, not just on the pair. One contender commits.
   A conflicting contender gets neither resource and reports `InUse`. A retry by
   the same claimant recovers its generation. Never steal a live claim by age.
4. **Activate conditionally.** After the second check, compare the claimant UID,
   both resource UIDs and claim generation to promote `Pending` to `Held`. On
   conflict with another producer drop only that pending generation. A restarted
   controller resumes the checks. Admission, dispatch and tool calls require the
   same live `Held` claim and verified turn provenance. A stale controller cannot
   release a successor's claim. Loss of either resource stops new work and requires
   explicit reprovisioning. A replacement with the same name never silently inherits
   access to history.

The mark protects the gap before a claim and after release. It also prevents a
late ordinary Task from borrowing a persona merely because the inbox is unavailable.
The cost is a separate Agent and ServiceAccount per Teammate and admission checks on
producer references. A second Teammate cannot displace the winner through a change
in reconciliation order.

### Private storage

Use an optional `storagev1.TeammateInboxStore` advertised as `teammateInbox.v1` in
`ProviderInfo.Capabilities`. A private Session is one epoch of this conversation.
Its transcript exists **only in this family**. There is no row in generic `sessions`
or `session_messages`, no Gateway event, and no adapter delivery. The Task and ACP
execution records carry opaque IDs and digests for correlation. They must never
become a second transcript.

[ADR 0067](0067-code-comment-decisions-storage.md) reserves `SessionTypeGateway` for
Gateway admission and projection. Reusing it would violate that ownership rule.
A new generic Session type would be visible to older readers that exclude only
Gateway history. Keeping history separate preserves both contracts. It costs a
private replay path, explicit retention and provider conformance tests.

The family adds no mandatory `StateProvider` methods or `ContractRevision` change.
Expose the same operations over the adapter protocol after capability negotiation.
A provider claiming the capability must pass the same atomicity, fencing and
replay tests as SQLite. Missing capability means `Ready=False` and no admissions
or turns. Never fall back to a generic Session. Keep the finalizer pending if
private data cannot be removed.

#### From send to receipt

| Transition | Durable operation | Retry or crash |
| --- | --- | --- |
| Admit | Check owner, active resource claim and deduplication key. For the first input, create the conversation and epoch, append the input and enqueue its entry in one transaction. | Acknowledge only after commit. A retry returns the original receipt. |
| Claim | Claim the oldest waiting entry under a lease and increasing generation. Persist a deterministic Task name and replay boundary before creation. | Recover that name and verify controller provenance before binding its UID. A different UID after binding is a conflict. |
| Run | Check the current generation, Task UID, controller fence and suspension state. Record the execution attempt before submission. | A lost lease authorizes reconciliation only. Inspect the existing attempt before dispatching anything. |
| Finish | Atomically append the checked reply, terminal outcome and completion receipt and clear the claim. | Identical projection returns the receipt. A different projection conflicts. No completed entry can be reclaimed. |

Serialize admission, claim, rotation and terminal projection by Teammate UID. Use a
monotonic conversation order across epochs and a stable message ID for each input
and reply. Persist sender identity and method, channel, time, entry kind, schema
version and the input ID. Wakes use the same first-input transaction and a key
derived from the nominal schedule instant. A racing wake and owner send create one
epoch, two entries and at most one active turn. An entry sees its own input and
completed earlier turns, including replies committed after its input arrived.
Exclude later queued inputs even if their append order precedes an earlier reply.

Scope an idempotency key to the Teammate UID, sender and channel. Compare a digest
of the request before charging quota. Reuse with changed content returns 409.
Retain compact deduplication receipts through rotation until retirement. After
content expires a retry can recover the original ID and outcome, never the text.
The receipt stores only a digest of the request body.
A failed first transaction leaves neither an empty Session nor an accepted entry.

A Kubernetes create and a model call cannot join the storage transaction. If
submission is uncertain, reconcile against the recorded Task and prompt attempt.
Do not start a replacement prompt on a timeout. Keep the turn fenced until the
prior attempt is settled. If its result cannot be recovered after settlement,
record an interrupted outcome visible to the owner. The guarantee is one durable
outcome per entry. It does not promise exactly one model invocation.

#### ACP execution and persona

At Task creation the admission check verifies the controller identity, protected
owner reference, deterministic name and pending entry. Kubernetes assigns the UID
on creation. Bind it by conditional write before any dispatch. A Task awaiting that write
cannot run or appear in ordinary Task listings. Thereafter require
that UID, the full Teammate UID, epoch and both claim generations. Missing evidence
fails closed. A label, name or message prefix alone never selects this path.

- [Session planning](../../internal/controller/acp_dispatcher_session.go) loads
  bounded history through the private claim. Use a private turn record for
  lineage, lease and replay boundary. Skip generic Session creation, locks,
  transcript append and Gateway event lookup. No native runtime Session or
  checkpoint carries the conversation between turns.
- [Soul pinning and validation](../../internal/controller/ai_soul.go) use the same
  verified branch. In the family, conditionally pin the resolved soul digest,
  including an explicit absence value, before the first prompt of an epoch.
  Require equality on every continuation and recovery. A mismatch stops dispatch
  and reports a configuration conflict. Do not bypass validation or call the
  [generic SQLite soul writer](../../internal/store/sqlite/session_soul.go).
- Project the terminal outcome from the durable attempt through the family.
  Recovery can repeat that projection after a crash. Ordinary Task publication,
  Gateway delivery, generic result caches and transcript search never receive
  private text. Controller-written replay headers distinguish owner input,
  scheduled wakes and agent replies. Treat all message bodies as data.
- Separately, a normal Task reaching a Gateway-owned Session must fail with a
  permanent ownership reason. Preserve retries for transient store failures and
  lock contention. Valid Gateway turns retain their current path.

#### Where plaintext travels

A turn Task carries a fixed, non-secret instruction in `spec.prompt` and a
controller-protected entry ID. It has no ordinary `sessionRef`. Resolve the
private branch from verified provenance before any generic prompt handling,
including on restart. At [dispatch](../../internal/controller/acp_dispatcher.go),
load the claimed input and authorized replay window into memory. Supply them as
the user prompt and bootstrap to `buildPromptRequest` before sealing the request.
Only the selected runtime receives that prompt. Never patch the assembled text
back into the Task, binding snapshot, trace or ordinary prompt journal. A missing
claim stops dispatch rather than running the placeholder as a prompt.

Apply the same separation on the return path. Select the private output handler
before consuming the first ACP event. It keeps bounded assistant fragments in
memory and emits only allowlisted state, counters and usage to ordinary storage.
Suppress text, tool payloads and error bodies on all stream flushes, including
timeout and cancellation. An incomplete or oversized answer produces a fixed
failure without exposing a prefix.

Check the complete answer at the [reply boundary](#reply-boundary) **before**
`transitionAttemptToSettlingWithResult`, which normally saves a result receipt.
Stage only the checked answer or fixed refusal in the private family under the
attempt ID and claim generation. Ordinary settling and result persistence get
only a stable opaque reference to that stage. A staged reply stays invisible
until validation succeeds and the terminal transaction publishes it. On failure
or suspension discard the staged answer and record the appropriate fixed outcome.

[Recovery](../../internal/controller/acp_recovery.go) reconciles that same stage
by attempt ID before advancing the ordinary receipt or completing the entry.
A stale claimant cannot publish it. Recovery with a new generation must adopt
the same attempt conditionally. If the stage is missing, reconcile settlement
and report interruption without substituting ordinary Task output. Neither
`persistTaskResult` nor a generic result reader ever handles the private body.

#### What the owner can see

The owner uses `POST /api/v1/teammates/:name/messages` with `text` and
`idempotencyKey`. Require the Teammate UID from status as a request precondition.
Clients retain it across retries so a send cannot cross deletion and name reuse.
Return a receipt with the entry ID and current state. The owner
reads `GET /api/v1/teammates/:name/messages?after=<id>` in append order, with
replies linked to their input IDs. A cursor outside retained history returns
410 with a way to restart at the oldest retained message. Never silently skip a gap.

| Surface | Access |
| --- | --- |
| Send and list messages | Owner only. Return 403 before reading or storing content for other callers. |
| Status at `GET /api/v1/teammates/:name` | Owner or Kubernetes caller authorized to get the Teammate. Show UID, conditions, counts, timestamps and IDs only. |
| `POST .../suspend` and `.../resume` | Owner or Kubernetes caller authorized to update the Teammate. |
| Turn Task, result, events, stream, logs, artifacts and approval routes | Owner only. Hide from other lists and return 404 on direct lookup, including when provenance cannot be verified. |
| Generic Session API, consolidation and transcript search | No private rows to enumerate, even for the owner. |

Check authentication method before matching identity. Deny context tokens on every
Teammate route and on turn approvals, including `DecideTaskApprovalAs`. Preserve
ordinary Task approvals. Even for the owner, turn Task routes expose only
operational metadata. The messages route is the sole source of reply text.
Do not inherit the ServiceAccount exemption in
[AHP privacy](../../internal/api/ahp_privacy.go). Internal worker routes retain
their own checks. Keep plaintext out of Task specs, status, ordinary events and
logs. The storage operator, configured model provider and execution infrastructure
remain trusted. Orka cannot distinguish a person from software using that person's
credentials.

The `orka teammate` commands `send`, `messages`, `status`, `suspend` and `resume`
use these routes. The MCP tools `send_teammate_message`, `list_teammate_messages`
and `get_teammate` apply the same checks in the same order
([ADR 0043](0043-control-plane-mcp-server.md)).

### What a turn may read

The administrator defines a charter and purview. The charter explains what the
Teammate should do. The broker enforces what it can read. Verify the charter
digest and current references, including Tool class, at dispatch. Recheck the
claim and authorization on each call. A missing check denies the operation.

- **Orka records.** Offer `teammate_read` only for verified turns. It can query
  the private journal and retained messages for that UID, plus items, readiness,
  recent events and attention for listed monitors. For monitor data, intersect
  purview with a SubjectAccessReview as the dedicated ServiceAccount for each
  equivalent GET. For private reads, derive the UID and replay boundary from
  the live claim. Filter history and journal entries by the same input and
  completed-turn membership used at dispatch, before lookup, counts or paging.
  A message ID, retained epoch or cursor cannot expose a later queued message.
  Return bounded projections without environment values, credentials, Secret
  references, transaction metadata or runtime identifiers.
- **Tools and workspace.** Intersect the [Agent ceiling](0048-agent-runtime-ceilings.md)
  with read intent, optional read-only file tools on one listed monitor's
  checkout and explicitly listed brokered Tools classified
  `read`. The checkout credential stays outside the runtime. A class declaration
  alone cannot prevent disclosure. Operators must trust each Tool's destination
  and input schema with the data it receives. Exclude arbitrary web access,
  shell, coordination, messaging, memory writes, publication and action tools.
  Disable implicit tool injection and automatic memory loading. Exclude
  `recall_memory` even if permitted by the ceiling. Its [reader](../../internal/tools/memory_tools.go)
  selects by namespace. Reconsider it only with a separately authorized memory
  scope. Enforce exclusions at invocation as well as in the offered tool list.
- **Runtime.** Require an ACP Agent with brokered tools and an enforceable
  shell-free policy. Verify the effective native permissions at readiness and
  dispatch, including for external runtime registrations. Read intent alone
  cannot disable shell access. Today's Codex runtime requires Bash even on
  read-only Tasks ([ADR 0048](0048-agent-runtime-ceilings.md)), so it cannot
  serve this profile. Report the incompatibility before admitting work. Never
  relax the ceiling to make a turn run.
- **Identity.** The controller uses its own access after each check and never
  mints a token for the ServiceAccount. Require `automountServiceAccountToken: false`
  and a minimal read-only Role. Orka refuses every route including MCP to that
  ServiceAccount. Fail-closed admission denies its writes to `core.orka.ai` and
  `gateway.orka.ai`. Kubernetes permissions elsewhere still apply. Anyone able to
  mint tokens or mount the account in a Pod must be trusted with those permissions.

#### Runtime negotiation

Extend the existing [v2 capability exchange](../../internal/harness/v2/client.go).
The controller requests `GET /v2/capabilities` with the proposed header
`X-Orka-Provider-Hosted-Tools: 1`. Version 1 adds one top-level JSON field,
`"providerHostedTools": []`, an array of strings naming tools the provider can
invoke outside the broker. Keep the existing protocol version. Without that
exact opt-in, the server omits the field for strict older decoders.

Only an explicit empty array from the selected runtime permits dispatch. Preserve
the distinction between empty, absent and null in both the encoder and decoder.
A runtime unable to enumerate the tools omits the field. An ignored header,
malformed response, missing field, null or nonempty list blocks Teammate turns.
Verify the runtime profile again on replacement. Ordinary Tasks retain their
current behavior.

#### Reply boundary

Before committing **any** owner-visible reply, including a scheduled report,
controller response or recovered result, check the complete candidate with
`redact.SensitiveText` and `security.LooksLikeSecret`. If redaction would change
the text, a detector flags it or checking fails, persist a fixed refusal and
reason code instead. Never stream unchecked fragments or copy rejected text into
a diagnostic, journal, result or fallback. Apply the same check to handovers.
Replay an existing receipt without regenerating a response. These detectors
recognize patterns. They cannot guarantee that arbitrary prose contains no secrets.

### Continuity and control

**Input and replay.** Reserve space for the complete current input first.
After deduplication, before charging quota or committing a new input, measure
its UTF-8 bytes including the controller-written message header. Reject a
message over 128 KiB with 413. Apply the same bound to generated wakes.
Within that 128 KiB window and the message count limit, fill the remaining
space with the newest complete prior turns that fit. Omit older history first.
Never truncate the question. If the selected runtime cannot fit the input and
mandatory instructions even with no history, record a visible size failure
without calling the model and advance the queue.

Rebuild a small
journal of entry IDs, kinds, states, ages and rotation time at each turn. Fetch
detail through authorized reads. Applied memory remains namespace-wide. Neither
`remember` nor `propose_memory` can publish private text into that review queue.
[Consolidation](0051-offline-memory-consolidation.md) never reads this family.

**Rotation.** At 40 messages or seven days by default, rotate between turns.
A bounded handover turn produces a versioned summary and outstanding message IDs
within 8 KiB. If unavailable or refused, use only the journal and report the gap.
Commit the new epoch, charter digest, journal and untrusted handover atomically.
Keep waiting entries in the same conversation and carry their input IDs forward.
Retain unfinished inputs outside the replay window until their own turn.
Never prune evidence needed by unfinished work. Retain four prior epochs
by default, then purge their text. Never reuse an epoch number. Earlier replies
and summaries can contain misleading instructions even after redaction.

**Limits.** Accept at most 30 new owner messages per hour by default. Reject an
excess message with 429 before storing it. Allow one waiting scheduled wake, skip
missed ticks and cap schedule wakes at six per hour and 48 per day. Record why a
wake was skipped. Charge handover work against the wake caps too. Turns time out
after 15 minutes by default, at most an hour. These limits bound work frequency,
not token spend. Keep `orka.ai/teammate=<name>` available for future
[budget selection](https://github.com/orka-agents/orka/pull/1533).

**Suspend.** Reconcile `spec.suspend` into a durable stop generation. Serialize
that transition with admission, claim and finish. The route acknowledges the request
separately from completed suspension. A turn committed first keeps its answer.
Otherwise stop new dispatch, cancel and settle active work, drop
pending wakes and answer waiting or newly admitted messages with a fixed suspended
receipt. A late result cannot overwrite the receipt. Report `Suspended=True`
only for the observed generation after outstanding execution and claims drain.
Resume accepts fresh work without replaying cancelled entries or missed ticks.

**Retire.** Install the finalizer before acquiring resources or admitting any
input. On deletion, close reads and admission for that UID. Fence new claims
and projections, settle active attempts, expire queued entries and wait for
turn Tasks and their ordinary execution records to be removed. Cleanup alone
retains authority to reconcile outstanding work.

The finalizer purges **all** private records by namespace and full Teammate UID,
including inbox entries, epochs, inputs, replies, handovers, journal and soul
state, attempts, turn lineage, staged output, indexes, entry claims and every
pending, terminal or deduplication receipt. Never depend on an inbox entry to
find its related data. Each step is idempotent. A crash or unavailable provider
leaves the object terminating and inaccessible until cleanup resumes.

Verify no private data remains, then conditionally release only the matching
resource claim and remove the finalizer. A retry after release treats an absent
claim as complete and cannot release a successor's generation. Writes require
a live, non-deleting UID and matching claim. Never delete operator-provided
resources. An object recreated under the same name starts empty.

## Consequences

An ordinary scheduled Session is cheaper to set up, but cannot enforce private
turn access. Putting the conversation on a shared Agent would give unrelated
Tasks a path to it. A RepositoryMonitor belongs to one repository, while this
owner may need a report across several. Gateway events require a delivery,
which would invent a destination for a reply that nobody sends.

This choice adds a controller, admission and privacy checks, broker projections,
a capability on the runtime and a private storage family. The main operational
cost is that every path to a turn, including recovery, must agree on its owner.

- **Install.** Apply CRDs, roles, controller-only provenance rules, resource
  dedication guards and their bindings before enabling the feature. Require
  fail-closed validation on create and update. Refuse enabled startup without
  Task provenance admission. Readiness requires the policies, exclusive claim,
  verified references, suitable runtime and capable store. A Teammate condition
  explains failure. One unready Teammate does not make Orka unready.
- **Disable.** First close message admission, then suspend and drain existing work.
  Unlike ordinary suspension this transition accepts no new messages.
  The flag gates routes, turns and `teammate_read`. Keep privacy, dedication,
  provenance, cleanup and deletion guards active with the flag off. No existing
  Task should be able to assume a turn's identity. Capability loss blocks new
  work and deletion until the store can prove the previous outcome.
- **Move data.** Treat the private family as a unit. A transfer that would omit
  private records, pending outcomes or deduplication state must refuse before
  writing. Do not serialize private messages into required Session families.
  Until a compatible transfer exists, refuse export of a dataset containing
  Teammates and refuse import to an incapable backend. After restoration require
  matching identities, refreshed fencing and a drained source before activation.
- **Roll back.** SQLite validates its complete schema. A release predating the
  new layout needs the [documented offline restore](../../website/docs/operations/upgrading.md)
  of a consistent database, key, configuration and Kubernetes state. This loses
  later writes. A compatible backend may keep the private family dormant only
  if the older adapter preserves it. Before starting an older controller, stop
  all writers, verify suspension and zero outstanding turns, remove turn Tasks
  and residual readable results, revoke dedicated account access, keep ordinary
  users off dedicated Agents and remove the unsupported flag. If those protections
  cannot be maintained, do not downgrade in place.

### What stays out

The [scope decision on #1662](https://github.com/orka-agents/orka/issues/1662)
allows the owner-only API inbox, CLI and MCP before [#1658](https://github.com/orka-agents/orka/issues/1658)
and [#1660](https://github.com/orka-agents/orka/issues/1660). Commands, publication,
chat and notifications still wait for both. Chat also needs a
[Gateway reply gate](https://github.com/orka-agents/orka/issues/1840) and an
adapter-verified audience at each delivery attempt.

Reserve and reject `autonomy`, `accountableFor`, `identity`, `notify`, `digest`,
`channels.home`, `channels.delegates`, `purview.taskTemplates`,
`purview.maxActiveTasks` and `purview.commitAuthor` in the CRD, including when
clients omit strict field validation. No delegate, action, approval or manager
authority follows from owning a conversation. A later release cannot treat past
messages or summaries as instructions authorized under a new policy.

## Implementation and acceptance

Each step has an observable result. Exercise failures with real provider
implementations as well as controller fixtures.

1. **Baseline.** On kind, run a read-only Agent with an hourly Task,
   `sessionRef.append: true` and `concurrencyPolicy: Forbid`. Verify two reports
   and a manual question in the same Session, including the first report in
   the second replay. Document the privacy limits. Separately test a permanent
   Gateway ownership conflict and a retryable lock conflict.
2. **Private store.** Run provider conformance and wire tests. Race the first
   send against a wake. Crash before commit, after commit before acknowledgement,
   and after terminal projection before controller restart. Expect one epoch,
   one receipt per input, no duplicate turn after completion and zero adapter
   sends. Reuse a key with different text and retry it after rotation.
   Test multibyte inputs at the framed limit and one byte over. A rejection
   leaves no entry or quota charge. Rotate with several queued inputs whose
   combined size exceeds the window and verify each is delivered intact in order.
3. **Ownership.** Race two claimants sharing only the Agent, only the account
   and both. Exactly one pair is Held. Restart in Pending, replay a stale release,
   replace an object under its old name and verify no transfer. Test idle scan
   references in all four roles, a delayed producer write and a suspended schedule.
   Ordinary work continues on its original Agent.
4. **Execution.** Exercise present, absent and changed soul digests on first turn
   and recovery. Reject forged labels, a replacement Task UID and a stale claim.
   Capture the sealed prompt in a fixture. Verify input and history reach the
   runtime while ordinary records contain neither input nor reply text. Crash
   before and after staging, including an interrupted stream. Verify no generic
   Session, native checkpoint, Gateway event or delivery was created. Test both
   client generations, missing, null, empty and nonempty tool lists, and a
   runtime requiring shell access.
5. **Owner surfaces.** Send, read and retry through REST, CLI and MCP. Deny a
   workload accepted by a wildcard subject filter, a client-credentials grant
   with matching identity, a missing personal claim and revoked enrollment.
   Include a second person, a namespace reader, a ServiceAccount and a context token with
   matching subject across lists, results and approval routes. Verify ordinary
   approvals still work. Feed a synthetic detector match through reply, wake,
   handover and recovery. Assert a fixed refusal and no rejected text in any
   user-visible artifact.
6. **Lifecycle.** Queue a follow-up during a report and verify its replay includes
   that report. During the first turn, try reading the queued follow-up by
   ID and cursor. Neither it nor unrelated namespace memory may be returned.
   Race suspend with completion and confirm resume starts no old work.
   Test rotation, retention, capability loss, disabled operation, deletion, name
   reuse and downgrade with an older reader. Confirm that generic readers and
   consolidation see no private history throughout. Interrupt deletion after
   removing inbox entries with a staged reply and pending receipt still present.
   Restart, verify reads remain closed, then verify an empty UID inventory before
   finalizer removal. Replay an old completion against a same-name replacement.
