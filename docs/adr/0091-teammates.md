# 91. Teammates: an owned, long-lived agent with one private conversation

Date: 2026-12-13

## Status

Proposed. This record decides the first part of #1662: that a Teammate is a thin resource rather than a recipe, and that Orka can give one owner a private, durable conversation with it. It covers the resource and its references, its Session chain, an owner-only inbox and API channel with CLI and MCP equivalents, how the inbox is stored, turn provenance, bounded turns, retention, privacy, suspension and retirement. A Teammate in this record reads and replies. It causes no external effect.

- **Who may cause an external effect is a separate decision**, for a follow-up record. Delegates, monitor commands, Task templates, held approvals and their stop rules move there together, with chat and outbound delivery of a digest. This record refuses their configuration rather than accepting it silently (1.2, 4). Accepting the inbox doesn't accept #1662's authority model. These #1662 decisions stay open:
  - the Teammate's command identity, and where it is checked;
  - the owner, accountability and autonomy-level model, with delegation and who decides;
  - surface bindings, and the persona's handle on each surface;
  - the disclosure-policy reference and the budget selector;
  - memory scope and compartments;
  - the hierarchy rules, and what a worker inherits from its manager.
- **Build order.** #1662 asks that nothing be built before the reply gate (#1658) and comment-command admission hardening (#1660). That rule governs this record's implementation until a scope change on #1662 is recorded. The change this record needs exempts only the owner-only API inbox and its CLI and MCP equivalents, which is all this record builds (5.5).
- **Opt-in.** A new namespaced kind behind `--teammates-enabled`, off by default. An installation that creates no Teammate behaves as before, except that a Task reaching a gateway binding's Session fails instead of requeueing forever (6.1).
- **Storage.** Inbox entries are an optional record family that a backend announces as a capability, as [ADR 0067](0067-code-comment-decisions-storage.md) allows for optional families. There is no storage `ContractRevision` change, and a Teammate on a backend that doesn't announce the family never runs a turn (5.2). There is no new readiness gate.
- **What it adds:** the `Teammate` kind; one brokered read tool, `teammate_read`; a messages route on the API, with CLI and MCP tools over it; and the inbox record family.
- **What it needs first.** Task provenance admission must be installed (11). Budgets come from the proposed [ADR 0079](https://github.com/orka-agents/orka/pull/1533) when it lands; until then wake and message caps bound a Teammate (7.3).
- **It amends and supersedes no earlier record.**

Line references are to `main` at `8ee7736`, except in 2.3, 3.2, 5.1, 5.2, 5.4, 6.4 and the Impact section's storage and rollback items, which are to `main` at `9061f21`. Paths that start with `api/v1alpha1/`, `cmd/`, `config/`, `docs/`, `pkg/`, `workers/` or `website/` are from the repository root; all other paths are under `internal/`.

## Context

### What a Teammate is

A Teammate is a long-lived agent scoped to a project and owned by a person. It has a remit (what it is for) and a purview (which repositories and resources it can read). It keeps working memory across days, wakes on a schedule and on messages, and answers its owner.

#1662 also proposes that a Teammate drive Orka's own primitives, such as RepositoryMonitor commands, Tasks and Sessions, under an autonomy level for each class of action, and that people reach it from several channels. That is the follow-up record's decision. This record settles the part it rests on: one owner, one private conversation that survives restarts, rotation and suspension, and a way to retire it.

### What exists, and what is missing

| Property | Primitive that covers it today | Gap |
| --- | --- | --- |
| Persona, model, runtime | `Agent` with `systemPrompt`, digest-pinned `soul` (#598), runtime and `runtime.ceiling` ([ADR 0048](0048-agent-runtime-ceilings.md)) | none |
| Owned by a person | nothing. No owner field on Agent, Task or RepositoryMonitor | an owner whose conversation it is |
| Remit | the Agent's prompt and soul describe it | a charter bound to the object |
| Purview | per-object credential refs on monitors and Tasks; Kubernetes RBAC on API routes (`api/external_authorization.go:352`); Agent `use` ([ADR 0039](0039-agent-identities.md) stage 1) | one place that bounds everything a Teammate can read |
| Continuity | a Session belongs either to Tasks or to exactly one gateway binding (`store/sqlite/gateway_store.go:329-345`) | a Session the Teammate owns, which only its turns append to |
| Working memory | Sessions with transcript replay (at most `maxMessages` messages, default 50 at `api/v1alpha1/task_types.go:352`, and 128 KiB, `controller/acp_session_transcript.go:18-19`); governed memory ([ADR 0051](0051-offline-memory-consolidation.md)) | continuity beyond the replay bound; a private Session |
| Wakes on a schedule | scheduled Tasks (`spec.schedule`; each tick copies the spec, `controller/task_controller.go:4191-4222`) | none for the schedule itself |
| Channels | gateways and `orka.gateway.v1` adapters with durable, deduplicated ingress and FIFO turns per Session ([ADR 0012](0012-gateway-inbox-outbox-semantics.md), [ADR 0020](0020-gateway-session-canonical-history.md)); the control-plane MCP server ([ADR 0043](0043-control-plane-mcp-server.md)) | a direct API channel to a private conversation |

### What a recipe of today's primitives can't do

A Teammate can be approximated now: an Agent, an hourly scheduled Task that continues one Session, and the owner adding Tasks to that Session. Slice 1 does exactly that, to learn from it. It falls short in ways no recipe can fix:

- **No read path into Orka.** The MCP server's 12 tools cover Agents, Tasks and approvals (`api/mcp_tools.go:152-325`), not monitors, Sessions or the attention view, and a runtime holds no Orka credential by design.
- **No private conversation.** Any Task in the namespace can name a Session and join it: `POST /api/v1/tasks` checks no Session permission (`api/external_authorization.go:74`, `controller/session_manager.go:68-92`). A turn's result, events, logs and approvals are readable by anyone who may read Tasks in the namespace. Only AHP turns are hidden from people who don't own them, on every Task and Session route (`api/ahp_privacy.go:35-61`, applied across `api/server.go:465-495`).
- **No owner.** A scheduled Task that Orka copies has no person behind each run, and nothing records whose conversation a Session is.
- **Memory is namespace-wide.** Memory records carry `AgentName` as provenance only, recall filters come from the model's arguments, and listing is by namespace (`tools/memory_tools.go:94-152`, `store/sqlite/memory_store.go:114-119`).

### What a prototype on kind showed

A prototype on a kind cluster built a Teammate from these primitives alone: an Agent with a remit and memory tools, a schedule waking a Session the CLI created, and two channels, the CLI and a gateway binding. It worked end to end and found these gaps:

- **Channels can't share a Session.** Gateway ingress refuses a Session that Tasks own, and two bindings can't share one (`store/sqlite/gateway_store.go:329-345`). A CLI or scheduled Task on a binding's Session doesn't fail: every Session preparation error other than a configuration mismatch requeues it (`controller/acp_dispatcher.go:7340-7342`), so it retries until someone cancels it.
- **The agent can't tell who said what.** Sender and channel are stored with each Session message, but the transcript replayed to the agent keeps only role, an optional name and content (`controller/acp_session_transcript.go:65-70`, `controller/acp_dispatcher_session.go:1058-1063`), not the channel or whether the sender is the owner.
- **No way in to Orka's API from a turn.** An HTTP Tool pointed at the in-cluster API is refused as a private endpoint (`controller/tool_controller.go:274-297`), as it should be outside test fixtures, and a runtime holds no API credential by design.
- **No way to message a running agent.** `send_message` and `check_messages` are for sibling children (`tools/send_message.go:33-37`), and no public route posts a message to a Session. Gateway Sessions can't be read through the Session API (`api/handlers.go:1363-1364`).
- **Codex needs read intent to narrow its native tools** (`controller/acp_agent_configuration.go:221-232`); otherwise every native tool must be allowed.
- **No Teammate-wide pause.**
- **One repository per Task and one watched namespace per controller** (`api/v1alpha1/task_types.go:1179-1232`; `--watch-namespace`).

### Facts the design has to respect

These come from #1662 and #1664 and still hold:

- **Subset checks need a transaction.** A child is checked against its parent's `tctx` only when the parent has `spec.transaction` (`tools/transaction_context_authorization.go:50-52`).
- **`create_agent` isn't bounded by the creating Agent's ceiling** (`tools/create_agent.go:310-479`).
- **The namespace is the information boundary.** Memory, Tools, Sessions and RBAC are namespaced, and a namespace is a controller installation (#630).

## Decision

### 1. A thin resource

#### 1.1 Resource, not recipe

`Teammate` is a namespaced kind in `core.orka.ai/v1alpha1`. A resource is needed because:

- its turns must be provably its own, which only a controller that creates them can show (6.1);
- references must be checked against each other in one place;
- the owner must be recorded, so the conversation can be private to them;
- the Session must be private and outlive any one Task.

It stays thin. It references what its author wrote, and owns only its turn Tasks, its Sessions and its inbox entries.

- **References:** an Agent, a ServiceAccount, RepositoryMonitors it may read, read-only Tools and a charter.
- **Never created:** Agents, monitors, bindings, RBAC or Secrets.

#### 1.2 Shape

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Teammate
metadata:
  name: <name>
  namespace: <namespace>
spec:
  displayName: <display name>           # at most 64 characters
  owner:                                # immutable; a verified OIDC or GitHub person, never a context token (2.1)
    issuer: <issuer>
    subject: <subject>
    username: <username>
  agentRef: {name: <agent>}             # persona, model, runtime, ceiling; this Teammate's alone (3.3); immutable
  serviceAccountName: <sa>              # the subject of every read check; immutable
  charter:                              # the remit, rendered into every turn as operator text
    configMapRef: {name: <configmap>, key: charter.md}
    digest: sha256:<digest>
  purview:
    monitors: [<monitor>]               # monitors it may read
    tools: [<tool>]                     # extra read-only Tools its turns may use
    turnWorkspace: {monitor: <monitor>} # optional read-only checkout for its turns
  channels:
    maxMessagesPerSenderPerHour: 30     # the owner is the only sender in this record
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
status:
  conditions: []                        # Ready, Suspended
  session: {name: <session>, epoch: 3}
  inbox: {queued: 0, claimed: 0}       # counts of queued and claimed entries
  agentHold: Held                       # Pending | Held | InUse (3.3)
  lastWakeTime: <time>
  nextWakeTime: <time>
```

The schema also declares the fields a follow-up record may define: `autonomy`, `accountableFor`, `identity`, `notify`, `digest`, `channels.home`, `channels.delegates`, `purview.taskTemplates`, `purview.maxActiveTasks` and `purview.commitAuthor`. Each carries a validation rule that refuses any value. A manifest written for that record is therefore refused at admission rather than having those fields pruned as unknown, whatever field validation its client requests. A record that defines one of them replaces its rule.

Status carries names, counts, times and digests. It never carries message text, Secret values or tokens.

### 2. Owner

#### 2.1 Owner

`spec.owner` is a verified person: an OIDC issuer and subject or, once ADR 0090 lands and its sign-in sessions reach the Teammate routes, issuer `https://github.com` with the numeric user ID that 0090 stamps. It is required and immutable. Changing the owner means creating a new Teammate, so no conversation carries over to a person who never had it.

A caller is the owner only when it authenticated through one of those methods and its issuer and subject equal `spec.owner`'s (2.3). A Kubernetes token caller, a ServiceAccount included, is never the owner.

The owner sends messages, reads the whole conversation and the Teammate's status, and can suspend and resume it (8). An admin retires it by deleting it (10). Nobody else sends it messages or reads its conversation in this record.

#### 2.2 Who may create one

Orka ships admin and viewer roles for `teammates` and leaves the kind out of the API editor role, as the proposed ADR 0079 does for `TokenBudget`. A ValidatingAdmissionPolicy, using the CEL authorizer as ADR 0039's `use` policies do, refuses a create or an edit unless the caller may:

- `impersonate` the named ServiceAccount, because naming it lends its read permissions to the Teammate's turns (3.1);
- `use` the named Agent, checked even when `--agent-use-authorization-enabled` is off, as ADR 0090 does for sign-in sessions.

On an edit it checks only references that changed, as the Agent `use` policy does with its previous Agents (`config/agent-use-policy/agent_use_policy.yaml`).

A second policy, with `Teammate` as its `paramKind` as #1671's hold policy uses `WorkHold`, `parameterNotFoundAction: Allow` so a namespace without Teammates is untouched, and `failurePolicy: Fail`, denies every write to a `core.orka.ai` or `gateway.orka.ai` object by a request whose `userInfo.username` is a Teammate's ServiceAccount, and every write to a Teammate's status by anyone but the controller. A token someone mints for the ServiceAccount therefore can't write through the Kubernetes API either (3.1). A Teammate is not Ready unless these policies and their bindings exist.

#### 2.3 No transaction-scoped authority

A context token carries a transaction's scope and signed context, and those constraints are part of the authority it grants ([ADR 0011](0011-vendor-neutral-transaction-and-outbound-access.md)). A Teammate's conversation outlives any transaction: a message stored now shapes a scheduled turn after the transaction has expired, and turns carry no transaction (Known limitations). A SubjectAccessReview for the same issuer and subject can't reconstruct the transaction's scope or context.

So this record accepts no transaction-scoped authority for Teammate work:

- `spec.owner` is never a context-token principal, and a context-token caller is never the owner, even when its issuer and subject equal `spec.owner`'s. The API checks the verified authentication method (`UserInfo.AuthType`), not only `(issuer, subject)`.
- Every Teammate route refuses a context-token caller with 403 before it stores a message or reads anything (5.3).
- On a Teammate's turn Tasks, every Task route refuses a context-token caller as it refuses any reader who isn't the owner (5.4), on REST and on the MCP tools that replay those routes. That includes the shared approval paths. `decideApproval` and the in-process `DecideTaskApprovalAs` (`api/approval_handlers.go:133-136`, `:198`) admit an OIDC or context-token identity today, and `requestedByCaller` (`:306-315`) matches issuer and subject only. For a turn Task they admit only the owner, authenticated by a method 2.1 allows. Approvals on every other Task keep today's rules.

The same person can return with an independently authorized OIDC identity. A durable grant that lets a transaction's authority reach Teammate work later is out of scope. It would need its own scope, expiry, revocation and execution-time checks. Storing the original token is not such a grant, and Orka never stores a raw transaction token.

### 3. Purview: what a turn may read

#### 3.1 Layers, deny wins

Every read passes all of these, and any one refuses:

1. **RBAC.** `spec.serviceAccountName` is the subject of a SubjectAccessReview for each read, with the verbs and resource names the equivalent `GET` route uses. The ServiceAccount exists only to be checked. The Teammate controller never mints a token for it, and nothing in a turn holds one. The API refuses every route, reads and `POST /mcp` included, to a caller authenticated as a Teammate's ServiceAccount. Through the Kubernetes API, 2.2's second policy refuses its writes to `core.orka.ai` and `gateway.orka.ai` objects; writes in every other API group are bounded only by its RBAC, so its Role should hold no write verb at all (Known limitations). A token someone mints for it, or a Pod that mounts it, therefore can't write Orka's objects, and can't read Orka's routes around `teammate_read`'s projections and turn privacy either. The Role should grant only what `teammate_read`'s queries check, preferably on Orka's own subresources such as `repositorymonitors/items`, which the Kubernetes API doesn't serve; a grant on a resource the Kubernetes API serves stays readable there to anyone who can act as the ServiceAccount (Known limitations). The ServiceAccount must set `automountServiceAccountToken: false`, or the Teammate is not Ready. A Pod can still override that and mount it, so the API's refusal, the policy's write denials and the Role, not the automount setting, are the control. An error denies.
2. **`spec.purview`.** Monitors and Tools must be listed. RBAC is the ceiling an administrator controls; the lists narrow it for this Teammate.
3. **The Agent's ceiling** (ADR 0048) bounds the turn's tools (3.3).
4. **Suspension and bounds** (sections 7 and 8).

#### 3.2 Credentials

The Teammate holds no credential. Its turns run without a forge, cloud or Orka token. They read only through:

- **`teammate_read`**, which reads Orka's own records with the ServiceAccount as the subject of each check (3.3);
- **read-only Tools** in `purview.tools`, which hold their own credentials outside the runtime. Each must declare `brokeredToolClass: read` (`api/v1alpha1/agent_runtime_crd_types.go:36-38`); the Teammate isn't Ready while any listed Tool declares `write`, `coordination` or no class, and the controller builds each turn's tool policy from the Tools' current specs, so a Tool edited to another class drops out of the next turn;
- **the turn workspace**, when set: a read-only checkout of one purview monitor's repository, cloned with that monitor's credential reference, which stays out of the ACP process tree as `readCredentialRef` does for any `Task.spec.workspace`.

#### 3.3 Tools a turn gets

Every turn declares read intent, with or without a workspace, which is also what lets a runtime such as Codex narrow its native tools (`controller/acp_agent_configuration.go:221-232`). The controller builds each turn's tool policy:

- **Always:** `teammate_read`.
- **With a turn workspace:** read-only file tools on that checkout.
- **From the purview:** the Tools in `purview.tools`.
- **Memory:** `recall_memory` only.

It never offers tools that create Tasks or Agents (`delegate_task`, `create_container_task`, `create_agent`, `cancel_task`), sibling messaging (`send_message`, `check_messages`), the memory-writing tools `remember` and `propose_memory`, forge write tools, publication, `park_until`, `reply_in_conversation`, or `web_fetch` and `web_search`, which the broker counts as read-only but which are an outbound channel and an untrusted input (#1658).

**`teammate_read`** is a brokered built-in tool. The broker offers it only to a Teammate's turn Task, proven by exact Task UID against the turn the controller recorded on its inbox entry (5.2). It answers typed queries:

- the Teammate's own journal (6.3);
- its own conversation, including retained epochs, since transcript search refuses the Session type Teammate Sessions use (5.2);
- items, readiness and recent events of purview monitors;
- the attention view for its purview.

Each query runs the SubjectAccessReview of the equivalent `GET` route as the ServiceAccount, then reads with the controller's own access. It never authenticates as the ServiceAccount, which the API refuses (3.1). Results are projections, as MCP results are (ADR 0043): no environment values, Secret references, transaction metadata or runtime identifiers. They are redacted with `redact.SensitiveText` and framed as untrusted where they carry text from a forge or an agent.

The Teammate is not Ready while its Agent's ceiling allows any tool this section never offers. A runtime that sends provider-hosted tools of its own, such as a hosted web search (#1616), has the same outbound channel. Teammate turns therefore run only on a runtime whose capability response lists its provider-hosted tools and lists none, because a turn carries its owner's conversation. That is a new `providerHostedTools` field in `GET /v2/capabilities`: absent means unknown, and only an explicit empty list admits. The controller checks it at dispatch, when the runtime is up, as well as for Ready where it is known. v2 responses decode strictly (`harness/v2/client.go:873-874`), so a runtime sends the field only when the request asks for it with an opt-in header, as `GET /v2/capabilities` already does for native-session limits and operator access (`workers/acp/supervisor/server.go:540-551`). A controller that doesn't ask, including an older one after a rollback, never receives it, so controller and runtime images can change in either order. A Teammate's Agent must be an ACP runtime Agent; native `type: ai` Agents can't serve one.

Task admission refuses creating a Task that names a Teammate's Agent, and an update that newly names it, unless the Teammate controller created the Task. Task provenance admission protects the labels and owner reference that prove it, as it does for monitor Tasks. So the Agent's persona and memory provenance can't be borrowed.

The fence must not interrupt work that already uses the Agent, so a Teammate holds its Agent in steps, recorded in `status.agentHold`. Only the Teammate that keeps the Agent under section 9 records a mark, and `agentRef` is immutable, so a hold never moves to another Agent.

- **Check.** The controller lists the Agent's non-terminal Tasks from the API server, not from a cache, and the RepositoryMonitors and GatewayBindings that name it. If one of another creator exists, the hold is `InUse` and nothing is marked.
- **`Pending`.** Otherwise the controller records the mark, admission enforces it for new Tasks from then on, and the controller lists again from the API server.
- **`Held`.** The second list finds no non-terminal Task of another creator.
- **`InUse`.** It finds one, which can only have been created between the two lists. The controller drops the mark, so admission stops fencing the Agent and that Task runs on, binds and resumes as before. The Teammate isn't Ready, says which Tasks or objects hold it back, and starts again from the first step once they end.

From `Pending` on, the controller checks every Task of another creator that names the Agent when it binds the Task and before each prompt, and reads the hold from the API server. While the hold is `Pending` the Task waits; once it is `Held` the Task is refused; once it is `InUse` the Task runs.

A Teammate runs turns only while it holds its Agent, so a Teammate that can't hold its Agent interrupts nothing already using it.

### 4. No actions in this record

A Teammate in this record reads and replies. It has no action tool, class, autonomy level or executor, and nothing it writes becomes a command, a Task, a publication or an outbound message. Its only output is a reply its owner reads (5.2).

Who may cause an external effect through a Teammate is a follow-up record's decision. Delegates, monitor commands, Task templates, held approvals and their stop rules move there together, because each is part of one authority model. Chat (5.5) and outbound delivery of a digest go with them. Until that record is accepted:

- the CRD refuses their configuration (1.2), and no route, CLI command or MCP tool takes it;
- `teammate_act` doesn't exist, so a turn has no tool that requests an action;
- an upgrade to that record must not turn earlier inbox messages into commissions. A message, reply or handover stored under this record is conversation. No action may cite one as its source or its authorization, and nothing asked under this record is a pending request under a later one. Every inbox entry records the inbox schema it was admitted under (5.2), so a later record can tell these entries apart.

### 5. The inbox and the API channel

#### 5.1 The model

Every turn starts from an inbox entry: a message from the owner, or a wake from the schedule. A message entry holds:

- its channel, which in this record is always the API;
- its sender, as the API authenticated them, with the authentication method (2.3);
- its text, and an idempotency key.

The inbox keeps the gateway's rules (ADR 0012, ADR 0020):

- admission commits the entry and the owner's message into the Session in one transaction before the route acknowledges, as gateway admission appends its user message in the admitting transaction (`store/sqlite/gateway_store.go:61-165`), so a crash before the first turn still leaves the input its turn replays;
- a repeated idempotency key is recognized, not run twice;
- message text lives in the Session, never in a Task;
- one turn runs at a time, oldest entry first;
- the reply is committed with the turn, under a stable message ID.

A queued entry is re-checked before its turn starts: it runs only while the Teammate with the UID it names exists and isn't suspended (8).

#### 5.2 Where the inbox lives

Inbox entries are an optional record family, `teammateInbox.v1`, which a storage backend announces in `ProviderInfo.Capabilities`. [ADR 0067](0067-code-comment-decisions-storage.md) provides that route for optional families ("Contract revisions gate mandatory obligations"), so the family adds no mandatory obligation and no `ContractRevision` change.

The family is an optional interface, `storagev1.TeammateInboxStore`, outside the mandatory `StateProvider` (`pkg/storage/v1/provider.go:27`), as `DatasetExporter` sits outside it behind `export.v1` (`pkg/storage/v1/export.go:76`). Its methods admit an entry, claim the next one, record the turn Task, commit a turn's terminal projection, write the controller's own messages, list a Teammate's entries and Sessions, and delete them. The wire protocol gains one method for each, which the client calls only after `Describe` reports the capability, so an adapter that doesn't serve them is never asked. The conformance suite fails a provider that reports the capability without the interface, as it does for `export.v1`, and runs the family's contract tests only against providers that report it. The controller enables turns only on a backend that announces it. On any other backend, every Teammate is not Ready with a reason that names the missing capability, and the messages route refuses a message before storing it. Out-of-tree backends announce it through their `Describe` capabilities, as they announce `export.v1`.

**Why not gateway event records.** Writing Teammate entries as gateway events, with the Teammate's UID and name in their gateway and binding identity fields, fails before any reader sees them. The terminal projection that commits a turn's reply (`ProjectGatewayTerminal`, `store/sqlite/gateway_store.go:1154-1180`) validates its delivery against the admitted event (`validateGatewayTerminalProjection`, `:1244-1276`). The delivery must be `Pending`, and its gateway UID, generation and name, its binding and its conversation fields must equal the event's. A reply that no adapter delivers would have to be written already delivered, and a later chat reply would have to name the adapter's real Gateway and binding while its event names the Teammate. Protocol-aware readers would fix lookup but not these writes, and the owner-only API inbox already hits the first conflict. So the family reuses the gateway's ordering, claim and replay logic, not fictional Gateway identities.

**What the family stores.**

- **Conversation owner.** Every entry, and every Session the family writes, names the Teammate's namespace, name and UID as its owner. The family admits an entry only for the Teammate UID the controller supplies, never for a gateway or binding.
- **Delivery destination.** A separate, optional field. In this record it is always empty: an API message or a wake has no destination, because its reply is read, not sent. A later record that adds chat fills it with a destination the adapter verified (5.5).
- **Entry state.** The message itself is in the Session from admission on (5.1), and the entry records its stable message ID. Kind (message or wake), the sender and its authentication method for a message, the idempotency key, the received time, the inbox schema version, the claim and its lease, and the turn Task's name and UID once claimed.
- **Turn commit.** A turn's terminal projection commits, in one transaction, the reply into the Session, the entry's completion and the turn's outcome. A local reply creates no sendable delivery, so nothing is queued for any adapter. An entry with a destination, which only a later record creates, commits exactly one pending delivery to that destination in the same transaction.
- **Replay.** A repeated terminal projection with the same data returns the committed result, and one with different data conflicts, as Session turn finalization already does (ADR 0067, "Turn finalization replay rule"). An entry whose turn committed is never claimed again, so a restart after commit runs no second turn.

The Teammate controller claims entries itself, oldest first and one at a time per Teammate, under the gateway's claim and lease rules (ADR 0012). A claim fixes a turn Task name derived from the entry before the Task is created, and records the Task's UID on the entry once it is, so a re-claim after a crash adopts the existing Task instead of creating a second turn. The gateway dispatcher and the gateway records are unchanged, so no gateway event reaches a Teammate and no Teammate entry reaches an adapter.

**Sessions.** A Teammate Session's transcript messages are written only through the family. Its ACP turns record turn and lineage state through the Session turn store with transcript append skipped, as gateway turns do (`store/sqlite/session_turn_persistence.go:198`). A Teammate Session carries the Session type the gateway uses, because every Session reader other than the gateway's already hides that type: the general Session API (`api/handlers.go:1291`, `:1364`), transcript search (`api/task_transcript_search.go:80`) and scheduled consolidation, which reads only `task` and `chat` Sessions (`store/sqlite/memory_consolidation_runs.go:346`). An older controller's readers hide them too, which a new Session type wouldn't give. Its owner type is `teammate`, with the Teammate's UID as the owner reference, so the type is a visibility class and not a Gateway identity. Gateway admission accepts only a Session whose type, owner type and owner reference are its own (`store/sqlite/gateway_store.go:323-347`), so no gateway event can reach a Teammate Session.

**Teammate turns on the ACP path.** Main picks a Session's type from the through-message prefix (`controller/acp_dispatcher_session.go:388-390`) and verifies a gateway-type Session without lineage against a gateway event (`controller/acp_session.go:405-420`, `:427-445`). A Teammate turn has neither, so the ACP path gains a Teammate-aware branch:

- `planTaskSession` (`controller/acp_dispatcher_session.go:364`) selects the gateway Session type for a Task that is a verified Teammate turn: it carries the Teammate label and owner reference that Task provenance admission protects, and the family's claimed entry records its name and UID. The prefix never decides it, and no other Task gets that type through this branch.
- Lineage classification verifies a Teammate Session, one with owner type `teammate`, against that entry instead of a gateway event, and refuses it when the entry doesn't name this Task.
- Teammate turns use no native runtime session. The native-session store refuses the gateway Session type (`store/sqlite/native_session_store.go:53-55`), and this record keeps that refusal, so every turn replays the bounded transcript through its `throughMessageId`, as gateway turns do.

**Session writes.** Main's lock and append paths guard only the gateway owner type (`store/sqlite/session_store.go:482-514`, `:958-960`), so a Session with owner type `teammate` needs its own guards:

- The store refuses a Session lock and a message append on a Session with owner type `teammate` to every caller except the family's own methods: entry admission, the terminal projection, and the controller's own messages, such as the next epoch's opening message (6.2) and the reply to a message sent while suspended (8). It refuses an ACP Session lease, a turn record and a turn finalization on such a Session unless the turn's Task name and UID are the ones the family recorded on the claimed entry. This holds on every installation, whatever `--teammates-enabled` says, and is an obligation of every backend that announces the family; a backend that doesn't never holds such a Session (Impact).
- The family creates each Teammate Session with a permanent lock in `active_task`: a value no Task name can take, with no expiry, held until the family deletes the Session. Teammate turns never need it, because they are ACP agent Tasks, which never take that lock (`controller/task_controller.go:938`). They take the ACP Session lease when they dispatch, once the Task exists, bound to its name and UID, and that lease keeps its existing expiry and recovery rules. So no lock ever names a Task before the Task exists, and a controller crash leaves no lock to recover: the claim's lease expires, the re-claim adopts the turn Task by its derived name, and the ACP lease recovers as for any ACP turn. Main's lock path takes only an empty, expired or same-Task lock (`store/sqlite/session_store.go:522-529`), and its native append returns early without the lock (`controller/session_manager.go:195-197`), so a controller that doesn't know the family, an older one after a rollback included, can't lock or append to a Teammate Session through the native path. Its agent Tasks are held back by the Session type check (`controller/acp_dispatcher_session.go:389`, `controller/acp_session.go:247`) and, on a `gateway:` through-message, by the missing message (`controller/acp_dispatcher_session.go:481-489`).
- Teammate message IDs never start with `gateway:`, which the ACP path reads as a gateway turn (`controller/acp_dispatcher_session.go:389`).

#### 5.3 The API channel

- `POST /api/v1/teammates/:name/messages`, with `{text, idempotencyKey}`;
- `GET /api/v1/teammates/:name/messages?after=<id>`.

Only the owner may use them (2.1). The route resolves the Teammate, checks the caller's authentication method, and checks that its issuer and subject equal `spec.owner`'s. It refuses anyone else with 403 before it stores or reads anything, and a context-token caller whatever its issuer and subject (2.3). A Kubernetes token caller still gets the route's SubjectAccessReviews, as on any route (`api/external_authorization.go:364-366`), and then fails the owner check. A message over `channels.maxMessagesPerSenderPerHour` is refused with 429 before it is stored (7.3).

Beside them are:

- `GET /api/v1/teammates/:name`, for status, which holds no message text: the owner, or a Kubernetes token caller whose route review grants `get` on `teammates`;
- `POST .../suspend` and `.../resume`: the owner, or a Kubernetes token caller whose route review grants `update` on `teammates` (8).

Every Teammate route refuses a context-token caller (2.3). The `orka teammate` commands (`send`, `messages`, `status`, `suspend`, `resume`) are thin clients of these routes. So are three new MCP tools, each replaying its routes as ADR 0043 requires: `send_teammate_message`, `list_teammate_messages` and `get_teammate`. None of them exposes anything these routes don't.

#### 5.4 Who reads what

- The owner reads the whole conversation, through the messages route and its CLI and MCP equivalents.
- Nobody else reads a message or a reply through Orka in this record.
- Turn Tasks get the privacy AHP turns get today, on every Task route: result, events, stream, logs, approvals, artifacts and the MCP tools over them (`api/ahp_privacy.go`, applied across `api/server.go:465-495`). Only the owner can read them, authenticated by a method 2.1 allows. Everyone else gets 404, and turn Tasks are left out of every list they would appear in. That includes context-token callers (2.3) and every verified ServiceAccount: AHP privacy exempts any TokenReview ServiceAccount from its person check (`ahpPerson`, `api/ahp_privacy.go:31-33`), so a namespace ServiceAccount with Task RBAC can read an AHP turn, and turn-Task privacy is an explicit carve-out from that exemption. A ServiceAccount is never the owner (2.1), so none reads a turn Task through these routes. Internal `/internal/v1` worker routes keep their own caller checks. The API recognizes a turn Task by the Teammate label and owner reference that Task provenance admission protects, and confirms it against the inbox entry that records its UID (5.2). When that lookup fails, it answers 404. The Task objects themselves carry no message text.
- Whoever can read the store directly, or read Task objects through the Kubernetes API, is outside these checks, as for every Session and Task today.

#### 5.5 Building before the reply gate

#1662 asks that nothing be built before the reply gate (#1658) and comment-command admission hardening (#1660). That rule governs this record's implementation until a scope change on #1662 is recorded.

The scope change this record needs exempts only the owner-only API inbox and its CLI and MCP equivalents, which is everything this record builds (Slices). A reply the authenticated owner retrieves differs from a message Orka sends to a destination whose readers can change: it reaches only the person whose conversation it is, and nothing is sent anywhere. The exemption covers no command execution, publication, chat or outbound notification. Those keep both prerequisites, in the follow-up record.

Chat needs more than #1658. #1658 leaves out Gateway replies, `reply_in_conversation` included, so closing it doesn't clear chat. Chat waits for:

- a reply gate that covers Gateway replies, interim and final;
- the adapter verifying the intended audience at delivery, on every retry as well as the first attempt.

If the audience is unknown, or a direct conversation has gained a reader, nothing is sent. An owner's declaration that a conversation is direct, made when the channel is set up, can't establish that fact at a later delivery.

### 6. Continuity and memory

#### 6.1 One Session at a time, in a chain

A Teammate has one active Session, its current epoch, named `tm-<name>-<uid8>-<epoch>`. Every turn is a Task the Teammate controller creates for one inbox entry, with `sessionRef` set to that Session, `throughMessageId` and `promptIncluded`, as gateway turns do, so message text stays out of the Task. One turn at a time holds the Session lock.

The replayed transcript gives every message a controller-written header with its channel and whether it came from the owner or a wake, so the agent can tell who said what.

Task admission refuses a `sessionRef` that names a Teammate Session unless the Teammate controller created the Task, and the controller checks the same again when it takes the Session lock. A Task that reaches a Session another source owns, a Teammate's or a gateway binding's, fails with a reason that names the owner instead of requeueing, which also fixes the retry loop the prototype found. Together with the store's guards (5.2), nobody can write into a Teammate's history. A Teammate Session is never a publication Session: turns never write, so the lineage failure ADR 0082 describes for shared write Sessions can't arise.

#### 6.2 Compaction by rotation

The replay bound (`maxMessages`, 128 KiB) is the working window. When the transcript reaches `continuity.rotateAtMessages` (default 40), or its first turn is older than `continuity.maxAge` (default 7 days), the controller runs a handover turn. The agent returns a schema-versioned handover:

- a summary;
- the message IDs it still owes an answer;
- at most 8 KiB in total.

It is sanitized, and the controller refuses it when a credential detector (`redact.SensitiveText`, `security.LooksLikeSecret`) would change it.

The controller then starts the next epoch with an opening message it writes itself:

- the charter digest;
- the journal (6.3);
- the handover, marked as written by the agent and framed as untrusted.

Earlier epochs are kept for `continuity.retainEpochs` (default 4), then deleted. Retention finds a Teammate's Sessions by their owner reference, not through its inbox entries, so epochs that arrived without entries, as after an import, are deleted too. Session names are never reused (ADR 0067, "Deleted Session names are never reused").

#### 6.3 The journal

The journal is the Teammate's working state. The controller renders it, at the start of every turn, from records that already exist:

- its inbox entries and their states;
- its turn Tasks, which carry `orka.ai/teammate=<name>`, and their outcomes;
- the time of its last rotation.

It is an index of IDs, kinds, states and ages, never raw forge or agent text. The agent pulls detail through `teammate_read`, as the proposed ADR 0078 has monitor Tasks pull detail from files (#1532). Because it is rebuilt from records each time, a lost transcript costs conversation, not the inbox's state.

#### 6.4 Durable knowledge

Turns get no memory-writing tool. `remember` and `propose_memory` store a proposal's title and content for anyone with the namespace's review permission (`tools/memory_tools.go:630`), which would carry the private conversation out of it. Owner-scoped proposals are left to #1664's memory-scope record.

Long-form project knowledge, such as an agent-maintained wiki (#1542), reaches a Teammate as a read-only Tool in `purview.tools`, like any other Tool.

Applied memory is namespace-wide. A Teammate's namespace is therefore its information boundary, as it is for memory, Tools and RBAC today. A Teammate whose knowledge must stay private to its owner belongs in a namespace of its own, which today means its own installation (#630).

#### 6.5 Consolidation doesn't read Teammate Sessions

Scheduled consolidation (ADR 0051) reads only `task` and `chat` Sessions, so it never reads a Teammate's Sessions (5.2), and ADR 0051 needs no change. Consolidation scoped to one Teammate, reviewed by its owner, is left to a later slice.

#### 6.6 What never enters memory or status

Secrets and raw tokens never enter a reply the Teammate writes, the journal, a handover or status:

- the credential detectors refuse such text where the Teammate writes it;
- status holds only names, counts, times and digests.

### 7. Wakes

#### 7.1 What wakes a Teammate

- **A message:** at once, in order.
- **The schedule:** `wake.schedule` in `wake.timeZone`. Ticks follow scheduled Task rules: no overlap, a starting deadline, and missed ticks skipped, never replayed.

At most one wake waits at a time. A wake's reply is a local reply like any other, which the owner reads later.

#### 7.2 One turn at a time

A Teammate runs one turn at a time, so its queue and its Session never race each other. A turn times out after 15 minutes unless `wake.turnTimeout` says otherwise, up to one hour.

#### 7.3 Bounds

`wake.maxTurnsPerHour` (default 6) and `wake.maxTurnsPerDay` (default 48) bound schedule wakes; a tick over either is skipped. `channels.maxMessagesPerSenderPerHour` (default 30) bounds message turns per sender. A message over it is refused with 429 before it is stored, so it never queues.

Turn Tasks carry `orka.ai/teammate=<name>`, so a `TokenBudget` (proposed ADR 0079) can select them once it exists. A Teammate whose budget is exhausted stops waking, and its status says why.

### 8. Suspension

`spec.suspend`, set by the owner through the suspend route or by an admin, is the Teammate-wide stop:

- It cancels the running turn.
- It starts no new turns.
- Messages queued when it is suspended, or arriving while it is, get a controller-written reply saying so, and are not run on resume. A wake queued when it is suspended is dropped, and none is queued while it is suspended.
- Resume starts nothing that was cancelled.

Neither the Teammate, nor its ServiceAccount, nor any text can lift it. Stop the line (#1749), the Agent pause (#1161) and the installation hold (#1671) are stops for the follow-up record's actions. A turn Task is still an ordinary Task for any stop that applies to every Task.

### 9. Several Teammates

A namespace may hold any number of Teammates. Each has its own Agent, ServiceAccount, Session chain and owner. A Teammate that shares an Agent or a ServiceAccount with another is not Ready: the one created first (then the lower name) keeps it, and the other's condition names the conflict. Admission policies can't see other objects, so this is a Ready check, not an admission refusal.

`displayName` is how the Teammate appears in the CLI, the dashboard and status. Teammates don't message each other: a Teammate's ServiceAccount and its turns are never an owner, and no tool sends a message to one. Managers of Teammates and #1662's hierarchy rules are a later record.

### 10. Lifecycle

- **Ready** needs all of these:
  - `--teammates-enabled` is on, and the admission policies of 2.2 and their bindings exist;
  - the storage backend announces `teammateInbox.v1` (5.2);
  - the Agent exists, is an ACP runtime Agent, is this Teammate's alone, is `Held` (3.3), and its ceiling fits 3.3;
  - the ServiceAccount exists, is this Teammate's alone, holds no write on `teammates`, and sets `automountServiceAccountToken: false`;
  - every purview reference resolves, and every `purview.tools` entry declares `brokeredToolClass: read` (3.2);
  - the runtime advertises what its turns need (section 11).
- **Create.** The controller creates the first Session lazily, at the first turn.
- **Delete.** A finalizer:
  - cancels the running turn;
  - expires its queued entries;
  - deletes its inbox entries, and through the family every Session whose owner reference is its UID, since main's `DeleteSession` refuses the gateway Session type (`store/sqlite/session_store.go:264`).

  Its turn Tasks go with it through their owner reference. Applied memory stays as reviewed knowledge. Deleting is how a Teammate is retired.

### 11. Flags, capabilities and readiness

- `--teammates-enabled`, off by default, turns on the controller, `teammate_read` and the routes. With it off, a Teammate reports `Ready=False` with reason `Disabled`, and its references are ignored for Ready, but its Agent and Sessions stay reserved. Turn-Task privacy, Task admission for Teammate Agents and Sessions, and the store's Session write guards (5.2) stay in force with the flag off; the flag gates only the controller, `teammate_read` and the Teammate routes.
- **Task provenance admission is required.** The controller refuses to start with `--teammates-enabled` unless Task provenance admission is installed, as it already refuses for an agent identity issuer and the workspace provider API (`cmd/main.go:150-164`) and for the AHP host (`cmd/ahp_host.go:62-66`). Without it, a Task could carry forged Teammate labels and write into a Teammate's Session.
- **Capabilities.** A turn needs a runtime that serves brokered tools and advertises an empty `providerHostedTools` list (3.3). The controller checks the runtime's advertised capabilities (`GET /v2/capabilities`), and for an external runtime its registered tool allowlist, never the runtime's name. The storage backend must announce `teammateInbox.v1` (5.2).
- **No new readiness gate.**

## Worked example: a private Teammate for an installation's repositories

One Teammate reads an Orka project repository and the platform repository that deploys the installation, and answers its owner. It acts on nothing.

```yaml
apiVersion: core.orka.ai/v1alpha1
kind: Teammate
metadata:
  name: installation
  namespace: <namespace>
spec:
  displayName: Installation teammate
  owner: {issuer: <issuer>, subject: <owner-subject>, username: <owner>}
  agentRef: {name: installation-teammate}
  serviceAccountName: installation-teammate
  charter:
    configMapRef: {name: installation-teammate-charter, key: charter.md}
    digest: sha256:<digest>
  purview:
    monitors: [project, platform]       # <org>/<repo> and <org>/<platform-repo>
    tools: [cluster-status]             # an operator-provided read-only Tool
    turnWorkspace: {monitor: project}
  wake: {schedule: "0 * * * *", timeZone: UTC}
```

The installation-teammate ServiceAccount's Role allows `get` and `list` on the monitor items, work actions and events of `project` and `platform`, and nothing else. Nothing holds a token for it (3.1). The Teammate's Agent allows read-only file tools, `teammate_read`, `recall_memory` and `cluster-status`, which declares `brokeredToolClass: read`.

What it does:

- **On a message:** the owner runs `orka teammate send installation`, a turn answers, and `orka teammate messages installation` shows the reply. After a controller restart the reply is there once, and the turn doesn't run again.
- **On the schedule:** each hour a wake turn reads both monitors and the cluster status and leaves a reply the owner reads later. Nothing is sent anywhere.
- **Who else can read it:** nobody. A namespace reader who isn't the owner gets 404 for every turn Task and 403 from the messages route, and so does a context-token caller with the owner's issuer and subject.
- **Stopping and retiring:** `orka teammate suspend installation` cancels the running turn and starts none. Deleting the Teammate removes its Sessions, inbox entries and turn Tasks.
- **What it can't do:** queue a monitor command, start a Task, decide an approval, or post on a forge or in chat. A manifest that sets `autonomy`, `channels.delegates` or `purview.taskTemplates` is refused at admission (1.2).

## Alternatives considered

- **A recipe, with no new kind.** It gives no read path, no owner and no private Session (Context). Slice 1 builds it anyway, to learn the shape.
- **Fields on `Agent`.** An Agent is a persona that many Tasks and bindings may use, and its editors aren't its owners. An owner and a private conversation attached to an Agent would reach every Task on it.
- **A persona on `RepositoryMonitor`.** A monitor is one repository. A Teammate reads several repositories and keeps a conversation that isn't about any one of them.
- **Agent hosts ([ADR 0035](0035-agent-hosts.md)).** A host is a per-person Pod that relays a client and keeps process state. A Teammate keeps no process memory between turns, as parked turns don't ([ADR 0041](0041-data-only-parked-turns.md)).
- **The native autonomous coordinator** (`coordination.autonomous`). It is native-only, follows one goal through numbered iterations and has no channels.
- **One Session per channel.** That splits the state a Teammate exists to keep.
- **Inbox entries as gateway event records under the Teammate's identity.** Rejected. Gateway terminal projections on `main` require a pending delivery whose identities match the admitted event, so a local reply and a chat reply can't both be written faithfully (5.2).
- **Teammate owner fields on gateway event and delivery records.** Rejected. Gateway events are a mandatory family, so new fields would change `ContractRevision` for every backend (#512), and the terminal projection would still require a pending delivery for a reply nobody sends.
- **A new mandatory store type for the inbox.** Rejected for the same contract reason. An optional family announced as a capability adds no obligation for backends that don't host Teammates.
- **A new Session type for Teammate Sessions.** Rejected. Session readers hide only the gateway type today, so an older controller after a rollback would list a Teammate's conversation through the general Session API.
- **One record for the conversation and the authority model.** Rejected. A private, durable conversation for one owner can be proven on its own: send a message, restart, read one reply as the owner, deny another reader, suspend, then retire the Teammate. Who may cause an external effect is a different decision with different evidence, and keeping them together would hold the first back on the second.
- **Accept context-token callers as the owner.** Rejected (2.3). A transaction's scope and context can't be reconstructed when a stored message shapes a later turn.

## Consequences

- A person can give one Teammate a project and talk to it privately from the CLI, the API or MCP. Its conversation survives restarts, rotation and suspension.
- The Teammate holds no credential and has no action path. Its only output is a reply its owner reads.
- Its conversation is private to its owner on every Orka route, and transaction-scoped authority never reaches it.
- Working state survives a lost transcript, because the journal is rebuilt from records. Conversation older than the retained epochs survives only as handovers.
- Only backends that announce the inbox family can host Teammate turns.
- New surfaces to maintain:
  - the `Teammate` kind, its controller, its two admission policies and its roles;
  - `teammate_read` and its query projections;
  - the Teammate routes, their CLI commands and three MCP tools;
  - the `teammateInbox.v1` family: its optional interface, wire methods, capability, SQLite layout, and Sessions with owner type `teammate`;
  - the Teammate-aware branch of ACP Session planning and lineage classification (5.2);
  - channel and sender headers in the replayed transcript;
  - Task admission for Teammate Sessions and Agents, and AHP-style privacy for turn Tasks;
  - the API's refusal of every request authenticated as a Teammate's ServiceAccount, and of context-token callers on Teammate work and turn-Task approvals;
  - the two-step Agent hold (3.3);
  - the runtime capability `providerHostedTools`, behind an opt-in request header.

## Impact on existing installations

- **Nothing else changes without a Teammate.** The kind is new and `--teammates-enabled` is off by default. Every rule below applies only to objects that name a Teammate, to a Teammate's Sessions and Tasks, or to its ServiceAccount, except two that apply on every installation: the end of a retry loop (Tasks on another source's Session) and the in-tree SQLite layout (Storage).
- **Task provenance admission** must be installed before `--teammates-enabled` can be turned on (11).
- **Task admission** refuses creating a Task that names a Teammate's Agent or Session unless the Teammate controller created it. An Agent is fenced only from the moment a Teammate marks it (3.3). Tasks, RepositoryMonitors and GatewayBindings that already use it when a Teammate names it keep working as before: the Teammate doesn't mark it, or drops the mark, isn't Ready until they end, and says so.
- **Tasks on another source's Session, on every installation.** A Task whose `sessionRef` reaches a Session a gateway binding owns now fails with a reason that names the owner, instead of requeueing until its deadline (6.1). Such a Task could never run, so only how it ends changes.
- **Replay headers** (6.1) apply only to Teammate Sessions. Gateway Sessions bound to an Agent replay as today.
- **The API** refuses every route to a caller authenticated as a Teammate's ServiceAccount, reads included. No ServiceAccount is a Teammate's until a Teammate names it.
- **Approvals.** No new kind. On a turn Task, the shared approval paths admit only the owner and refuse context-token callers (2.3). Approvals on every other Task keep today's rules.
- **Gateways.** Unchanged. The dispatcher, the adapter protocol, gateway events and deliveries are untouched, and no binding can reach a Teammate.
- **Runtimes.** `providerHostedTools` is a new optional field in the capability response. Responses decode strictly, so a runtime sends it only to a controller that asks with the opt-in header (3.3), and controller and runtime images can upgrade or roll back in either order. A runtime that doesn't send it keeps serving every other Task as today; it just isn't admitted for Teammate turns.
- **MCP.** Three new tools replay new routes. No existing tool or permission changes (ADR 0043).
- **Monitors and memory consolidation** are unchanged. Consolidation already skips the Session type Teammate Sessions use (6.5).
- **Storage.** No `ContractRevision` change.
  - Inbox entries, turn commits and Teammate transcript messages are written through the optional `teammateInbox.v1` family, announced in `ProviderInfo.Capabilities` (5.2). A backend that doesn't announce it never holds a Teammate Session: the controller writes none there, and import refuses a dataset that holds one (below). Its Teammates are not Ready.
  - Teammate Sessions use the gateway Session type with owner type `teammate`, so existing Session readers hide them without change. The store's write guards (5.2) apply on every installation.
  - The in-tree SQLite backend gains the family's tables as a new documented layout, added by its forward migration (`website/docs/operations/upgrading.md`), on every installation that upgrades, whether or not it uses Teammates. SQLite compares the complete schema (`store/sqlite/schema.go:120-138`), so an image older than that layout refuses to open the store. Migration is forward-only, as for every layout change: rolling back past it needs the documented offline restoration of the database, its key, configuration and Kubernetes state, which also removes every Teammate record.
  - Out-of-tree backends add the family behind the capability, through the optional interface and its wire methods (5.2). An older adapter keeps serving everything else.
  - Export carries Teammate Sessions and their messages in the required `sessions` and `session_messages` families (`pkg/storage/v1/export_families.go:23-34`), and doesn't carry inbox entries. Orka's import refuses a dataset that holds a Session with owner type `teammate` unless the target backend announces `teammateInbox.v1`, so a private conversation never lands where nothing guards or deletes it. After an import, the controller finds no entries for a Teammate's current epoch and starts the next one, so it never replays a conversation its inbox didn't carry. Retention and the finalizer find the imported Sessions by owner reference (6.2, 10).
- **Upgrade order.** Apply the CRDs before the controller.
- **Turning Teammates off, or rolling back.** On the in-tree SQLite backend, rolling back past the family's layout is the documented offline restoration (Storage, above), not these steps. These steps turn Teammates off on a release that keeps the layout, and roll back a backend whose older adapter still opens the store. First suspend every Teammate (8). Then wait until each one's `Suspended` condition is `True` with `observedGeneration` equal to its `metadata.generation`, and its `status.inbox` reads `{queued: 0, claimed: 0}`. The controller writes `Suspended=True` only from a reconcile that no longer claims and that found, in one read of the family, no queued or claimed entry (expired claim leases included) and no ACP Session lease held on any Teammate Session (5.2). It writes `status.inbox` from that same read, so the status agrees with the store and no later reconcile claims again. Then delete every turn Task that carries `orka.ai/teammate=<name>` and wait until they are gone. Then delete each Teammate's ServiceAccount, which also invalidates every token minted for it, or remove every RoleBinding and ClusterRoleBinding that names it. An older API doesn't refuse that ServiceAccount (3.1), and its routes would otherwise read with the ServiceAccount's RBAC around `teammate_read`'s projections and turn privacy. Verify it before going on: `kubectl get serviceaccount <serviceaccount> -n <namespace>` returns NotFound, or `kubectl auth can-i --list --as=system:serviceaccount:<namespace>:<serviceaccount> -n <namespace>` shows no rule beyond what every ServiceAccount gets through groups. Only then remove `--teammates-enabled` from the controller's arguments, which an older controller rejects at start-up. Suspension cancels each Teammate's running turn, answers its queued messages and starts no new turn. What an older controller still does:
  - It ignores the `Teammate` kind and has no messages route. It never reads the inbox family, so a queued entry stays queued and runs nothing.
  - Its Session readers hide Teammate Sessions, because they hide the gateway Session type (5.2). Its lock path can't take the lock the family holds on each idle Teammate Session (`store/sqlite/session_store.go:522-529`), and its native append returns early without that lock (`controller/session_manager.go:195-197`), so no Task writes into a Teammate's history.
  - Its API knows no turn privacy, so a turn Task left in place would be readable by anyone who may read Tasks in the namespace. That is why the procedure deletes them; their replies are already in the Session.
  - It doesn't refuse requests by a Teammate's ServiceAccount (3.1), which is why the procedure removes the ServiceAccount or its bindings first, and it doesn't fence a Teammate's Agent.
  - It keeps using runtimes of this release, because it never sends the `providerHostedTools` opt-in header (3.3).

  Rolling back without these steps is unsupported: running turns continue as ordinary Tasks, and retained turn Tasks lose their privacy.
- **Breaking changes:** none.

## Known limitations and open questions

These are known gaps, left for the slices or a later record:

- **No delegates, actions, chat or digest delivery.** They are the follow-up record's (4). Until it is accepted, a Teammate talks only to its owner, through the API.
- **Orka can't tell an owner from the owner's agent** holding the owner's credential (ADR 0043, Consequences). An agent the owner runs with the owner's OIDC credential is the owner to Orka.
- **Memory is namespace-wide** (6.4). A Teammate whose knowledge must stay private needs its own namespace, which today means its own installation (#630).
- **One repository per Task, one namespace per installation.** The turn workspace is one purview monitor's repository (`api/v1alpha1/task_types.go:1179-1232`), and a Teammate lives in the controller's watched namespace (#630).
- **Agent-written text is replayed.** Handover notes and earlier replies are replayed to later turns, so an instruction planted in forge text that the agent repeats can recur. The journal carries IDs, not text, and the handover is framed as untrusted. With no action path, a planted instruction can mislead the owner but can't make the Teammate do anything.
- **The inbox family's fields** are decided (5.2), but they are only proven when slice 5 admits the first entries.
- **A backend that stops announcing `teammateInbox.v1`** keeps its Teammate Sessions under the family's idle lock, but its Teammates are not Ready and their finalizer can't delete those Sessions until the family returns.
- **Only the fields listed in 1.2 are refused.** A field a later record adds beyond them is pruned by this record's CRD unless the client requests strict field validation.
- **No transaction-token subset checks, and no transaction-scoped callers.** Teammate turns carry no transaction, so the child checks of `delegate_task` don't apply, and this record starts no child. Context-token callers are refused (2.3). A durable grant that would let them in needs its own scope, expiry, revocation and execution-time checks, and is out of scope.
- **Direct readers of the store or of Task objects** are outside Orka's privacy checks, as for every Session and Task (5.4).
- **Kubernetes access as the ServiceAccount.** Orka refuses every route to a Teammate's ServiceAccount (3.1), and 2.2's policy refuses its writes to `core.orka.ai` and `gateway.orka.ai` objects. Whatever else its RBAC grants, reads on resources the Kubernetes API serves and writes in other API groups, stays usable there by anyone who can mint a token for it or run a Pod as it. Its namespace's token and Pod creators are trusted with that, and its Role should hold no write verb.

Open questions for the owner of this record:

1. **Who may name an owner?** Recommendation: the admin role only, with `owner` immutable. Add owner consent (the named person accepts before the first wake) in a later slice.
2. **What are the default wake and message caps?** Recommendation: 6 turns an hour and 48 a day, and 30 messages an hour per sender, revisited once ADR 0079 budgets exist.
3. **What thresholds should rotation use?** Recommendation: 40 messages or 7 days, keeping 4 epochs, then measure handover quality against turn cost.
4. **Should a turn get a read-only workspace?** Recommendation: yes, optional and on one purview monitor's repository, because answering questions about code through a Task each time costs a Task each time.

## Slices

Each slice maps to one issue. Implementation waits for the scope change on #1662 (5.5), which this record asks to cover slices 3 to 7. Slice 1 adds no code and runs on a kind cluster with today's primitives, slice 2 is a fix for every installation, and slice 8 keeps both prerequisites. The rest ship behind `--teammates-enabled`, except the guards that section 11 keeps on with the flag off.

1. **The recipe, on kind, with no new code.** Add an example and a guide: an Agent with a read-only ceiling; an hourly scheduled Task whose spec continues one Session (`sessionRef` with `append: true`, `concurrencyPolicy: Forbid`); read-only Tools; the owner adding Tasks to that Session; and a written report as each run's result.
   - On a kind cluster, two consecutive scheduled runs append turns to the same Session, and the second run's prompt replays the first run's result from the Session transcript (checked in the Session's messages, not in model output).
   - A message Task the owner adds to the Session appends a third turn to the same Session.
   - The guide lists what the recipe can't do (Context) and links this record.
2. **Fail a Task that reaches another source's Session**, on every installation, with no flag (6.1).
   - A Task whose `sessionRef` names a gateway binding's Session fails with a reason that names the owner, instead of requeueing at session preparation until its deadline.
3. **The `Teammate` kind and its admission.** The CRD, with the follow-up record's fields declared and refused (1.2); admin and viewer roles; both admission policies of 2.2; Ready conditions for the Agent, the ServiceAccount, purview references and the shared Agent or ServiceAccount tie-break; the two-step Agent hold (3.3); the API's refusal of every request authenticated as a Teammate's ServiceAccount; the start-up check for Task provenance admission. No turns yet.
   - Creating a Teammate without `impersonate` on its ServiceAccount, or without `use` on its Agent, is refused.
   - A manifest that sets `autonomy`, `channels.delegates`, `purview.taskTemplates` or another field that 1.2 reserves is rejected at admission, with and without strict field validation on the request.
   - A request authenticated as a Teammate's ServiceAccount to any Orka route, `GET` routes and `POST /mcp` included, gets 403, and its `create` of a Task through the Kubernetes API is denied. With no Teammate in the namespace, requests by every other caller are unaffected.
   - Naming an Agent that a running Task of another creator uses leaves that Task running and resumable; the Teammate reports `InUse` and holds the Agent once the Task ends. A Task of another creator created after the Teammate holds the Agent is refused at admission.
   - The controller refuses to start with `--teammates-enabled` and no Task provenance admission.
4. **`providerHostedTools` in the runtime capability response** (3.3), sent only on the opt-in request header, in the built-in runtime images and the controller.
   - Each built-in runtime reports its provider-hosted tools when asked, and a runtime that sends a hosted web search lists it.
   - A controller that receives no field treats it as unknown, and a request without the header gets a response without the field, so an older controller still decodes responses from a runtime of this release.
5. **The Teammate's Session and its owner-only inbox.** The `teammateInbox.v1` family: its optional interface, wire methods, conformance tests, SQLite layout and capability, with the controller's claim loop, local replies and replay (5.2); the Teammate-aware ACP Session branch (5.2); the messages routes for the owner only, with the authentication-method check (2.3); one turn per entry; replay headers (6.1); Task admission and lock checks for Teammate Sessions and Agents; turn privacy on every Task route and on the approval paths (5.4); `teammate_read`; the status, suspend and resume routes.
   - The owner posts a message, a turn answers it, and `GET .../messages` shows the reply. A scheduled wake then appends its turn to the same Session.
   - **Restart after commit.** With a Gateway and an adapter that counts its sends in the namespace, restarting the controller right after a turn's terminal projection commits leaves one readable local reply for the owner, zero adapter sends, and no second turn when the entry is replayed.
   - The replayed transcript of the third turn shows each earlier message's channel and whether it came from the owner or a wake.
   - A native or ACP Task whose `sessionRef` names an idle Teammate Session, created with Task admission bypassed and with `--teammates-enabled` off, can neither lock the Session nor append to it, and an ACP Task that isn't the claimed entry's turn gets no lease or turn record on it.
   - A turn's ACP plan selects the gateway Session type and runs with no native runtime session, and its lineage is verified against the family's entry.
   - The next epoch's opening message and the reply to a message sent while suspended are written, though no turn Task holds the Session.
   - A provider that reports `teammateInbox.v1` without the interface fails conformance, and a wire client never calls the family's methods on an adapter that doesn't report it.
   - Importing a dataset that holds a Teammate Session into a backend that doesn't announce the family is refused.
   - A Task the Teammate controller didn't create, naming the Teammate's Session, is refused at admission.
   - A namespace reader who isn't the owner gets 404 for a turn's result and 403 from the messages route, and so does a verified ServiceAccount in the namespace whose Role grants `get` and `list` on `tasks`. Neither sees the turn in `GET /api/v1/tasks`. A context-token caller whose issuer and subject equal the owner's gets 403 from every Teammate route and 404 from the turn's Task routes, on REST and MCP, and can't decide an approval on a turn Task. The same caller still decides an approval on an ordinary Task as today.
   - On a backend that doesn't announce the family, the Teammate is not Ready and the messages route refuses a message before storing it.
   - `suspend: true` cancels the running turn and stops further wakes. A message sent while suspended gets the controller's reply and doesn't run on resume.
   - Deleting the Teammate removes its Sessions, inbox entries and turn Tasks, and the owner's `GET .../messages` then returns 404.
6. **The `orka teammate` commands and the three MCP tools** over slice 5's routes.
   - `orka teammate send` and `orka teammate messages` round-trip a message for the owner.
   - Each MCP tool makes the same checks, in the same order, as its REST route, as ADR 0043 requires, and none takes action, delegate or template configuration.
7. **Continuity.** Rotation and handover, the journal rendered into every turn, and retained epochs.
   - When the Session reaches the rotation threshold, the next turn runs in a new Session whose opening message carries the journal and the handover.
   - The old Session's name is never reused, and epochs beyond `retainEpochs` are deleted.
8. **Later.** The follow-up record: delegates, monitor commands, Task templates, held approvals and their stop rules, with chat and outbound digest delivery (4). Each with its own record or issue: budgets per Teammate with ADR 0079; consolidation scoped to one Teammate; workspaces with more than one repository; a Teammate in a namespace of its own (#630); acting as the owner once a requester-identity record admits it; Teammates that manage Teammates, under #1662's hierarchy rules.
