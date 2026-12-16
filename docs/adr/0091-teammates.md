# 91. Teammates: an owned, long-lived agent that acts only through Orka's own primitives

Date: 2026-12-13

## Status

Proposed. This record decides part of #1662: that a Teammate is a thin resource rather than a recipe, which fields are references and which are new, how a Teammate is suspended and retired, and where its actions are checked. It covers the Teammate row of #1664 for one Teammate on its own. It takes the owner, accountability and autonomy-level model proposed on #1662, and uses #1749 (stop the line), #1750 (a written report from controller records) and #1751 (announce, then act) as the mechanisms behind three of its parts, without redefining them.

It leaves these parts of #1662 and #1664 open, each for a later record: Teammates that manage Teammates and #1662's hierarchy rules; memory scope and compartments; a disclosure-policy reference; a persona handle on forge comment surfaces; and shared chat rooms, which wait for the reply gate (#1658, #1659). #1662 asks that nothing be built before the reply gate and comment-command admission hardening (#1660). Section 6.6 explains why the slices can come first, and why chat in shared rooms waits for the reply gate.

- **Opt-in.** A new namespaced kind behind `--teammates-enabled`, off by default. An installation that creates no Teammate behaves as before, except that a Task reaching a gateway binding's Session fails instead of requeueing forever (7.1), and a monitor command whose source is none of the API, comment, label or policy sources carries no person's override (5.4). The other rules that touch other objects (3.1, 3.3, 5.3, 6.3, 6.5 and 7.1) apply only to objects that name a Teammate or to a Teammate's own Sessions and Tasks.
- **No new readiness gate and no storage `ContractRevision` change.** Teammate state rides on records that every storage adapter already serves: gateway events and gateway-type Sessions, execution events and monitor command records, plus `ExternalEffect` objects in Kubernetes (Impact).
- **What it adds:** the `Teammate` kind; two brokered tools, `teammate_read` and `teammate_act`; one gate that turns an action request into an executed, held or refused action; a messages route on the API, with CLI and MCP tools over it; an optional `teammateRef` on `GatewayBinding`; and one rule for monitors, that a Teammate's commands never carry a person's override (5.4).
- **What it needs first, and from where.** Task provenance admission must be installed (14). `spec.suspend` is the Teammate-wide stop from the slice that adds the kind. The action gate also checks the per-Agent pause (#1161), the installation hold (#1671) and stop the line (#1749) as each lands. Budgets come from the proposed [ADR 0079](https://github.com/orka-agents/orka/pull/1533) when it lands; until then wake and message caps bound a Teammate (8.3).
- **Acting as the owner** waits for the requester-identity design, the proposed [ADR 0090](https://github.com/orka-agents/orka/pull/1764) (12.1). Until a record admits it, a Teammate never acts under a person's identity.
- **It amends and supersedes no earlier record.**

Line references are to `main` at `8ee7736`. Paths that start with `api/v1alpha1/`, `docs/`, `workers/` or `website/` are from the repository root; all other paths are under `internal/`.

## Context

### What a Teammate is

A Teammate is a long-lived agent scoped to a project and owned by a person. It has a remit (what it is for), a purview (which repositories and resources it can touch) and an autonomy level for each class of action: act and report, or ask first. It keeps working memory across days, wakes on a schedule and on events, and does its work by driving Orka's own primitives: RepositoryMonitor review, repair, update-branch and issue implementation, Tasks and Sessions. It reports to its owner with a written digest and asks for decisions.

It is one persona that people reach from several channels. Its owner might message it from the CLI, a manager agent the owner runs outside the cluster might instruct it through the API or MCP, and a colleague might write to it from a chat surface. All of them reach the same Teammate, with one identity, one memory and one view of the work in flight.

The motivating setup: a person's own manager agent controls one Teammate per project inside Orka, and each Teammate starts per-pull-request or per-issue work in Orka.

### What exists, and what is missing

| Property | Primitive that covers it today | Gap |
| --- | --- | --- |
| Persona, model, runtime | `Agent` with `systemPrompt`, digest-pinned `soul` (#598), runtime and `runtime.ceiling` ([ADR 0048](0048-agent-runtime-ceilings.md)) | none |
| Owned by a person | nothing. No owner field on Agent, Task or RepositoryMonitor | an owner who receives reports and decides |
| Remit | the Agent's prompt and soul describe it; nothing enforces it | a charter bound to the object and enforced per action class |
| Purview | per-object credential refs on monitors and Tasks; Kubernetes RBAC on API routes (`api/external_authorization.go:352`); Agent `use` ([ADR 0039](0039-agent-identities.md) stage 1) | one place that bounds everything an agent can reach |
| Autonomy per action class | tool allowlists (0048); brokered approvals only for qualified AgentKit and Foundry runtimes (`workers/acp/supervisor/env.go:175-187`); `permissionDecisions: Requester` for native shell and file calls | a level per class of action, checked in the controller |
| Continuity across channels | a Session belongs either to Tasks or to exactly one gateway binding (`store/sqlite/gateway_store.go:329-345`), so a CLI Task and a chat binding can't share one | a Session the Teammate owns, which every channel appends to |
| Working memory | Sessions with transcript replay (at most `maxMessages` messages, default 50 at `api/v1alpha1/task_types.go:352`, and 128 KiB, `controller/acp_session_transcript.go:18-19`); governed memory ([ADR 0051](0051-offline-memory-consolidation.md)) | continuity beyond the replay bound; a private Session |
| Wakes on a schedule | scheduled Tasks (`spec.schedule`; each tick copies the spec, `controller/task_controller.go:4191-4222`) | none for the schedule itself |
| Wakes on events | `park_until` with `approval`, `tasks` and `timer` ([ADR 0041](0041-data-only-parked-turns.md)), bounded at 32 continuations and refused with a schedule, a transaction or an identity-bound Agent | wakes on events that never end |
| Drives monitors | monitor commands over REST and the CLI (`api/monitor_handlers.go:1325-1344`) | an agent path to them; a narrower permission than the route's, which also needs `patch` on the monitor (`api/external_authorization.go:218-220`); the commanding actor is not recorded (`api/monitor_handlers.go:1234-1239` writes `orka-api`) |
| Drives Tasks and Sessions | `delegate_task`, `wait_for_tasks`; Tasks with `sessionRef` | starting work bounded by an owner's purview and levels |
| Channels | gateways and `orka.gateway.v1` adapters with durable, deduplicated ingress, FIFO turns per Session and delivery to the originating conversation ([ADR 0012](0012-gateway-inbox-outbox-semantics.md), [ADR 0020](0020-gateway-session-canonical-history.md)); the control-plane MCP server ([ADR 0043](0043-control-plane-mcp-server.md)) | one conversation that several channels share; a direct API channel; senders checked against an owner's delegation; sender and channel in the replayed transcript |
| Reports and questions | approvals inbox and attention view (`GET /api/v1/approvals`, `GET /api/v1/attention`); approval webhooks ([ADR 0053](0053-approval-webhook-events.md)) | a digest; questions routed to an owner |
| Stops | Task and Session cancel; monitor `suspend`, `stop` and `orka:pause` | per-Agent pause (#1161), installation hold (#1671) and stop the line (#1749) are open |

### What a recipe of today's primitives can't do

A Teammate can be approximated now: an Agent, an hourly scheduled Task that continues one Session, and the owner adding Tasks to that Session. Slice 1 does exactly that, to learn from it. It falls short in ways no recipe can fix:

- **No action path.** The MCP server's 12 tools cover Agents, Tasks and approvals (`api/mcp_tools.go:152-325`), not monitors, Sessions or the attention view. A brokered runtime gets `delegate_task` but no monitor tool. No OutboundAccessPolicy adapter issues a credential to Orka's own API without a parent transaction (`api/v1alpha1/outboundaccesspolicy_types.go:32-56`), and a Task that parks can't carry a transaction.
- **No levels.** The monitor command route needs `create` on `repositorymonitors/commands` and `runs` and `patch` on the monitor, whatever the intent (`api/external_authorization.go:218-220`). RBAC can't tell `review` from `stop`, and nothing can hold a call for an owner without a runtime that supports brokered approvals.
- **No private conversation.** Any Task in the namespace can name a Session and join it: `POST /api/v1/tasks` checks no Session permission (`api/external_authorization.go:74`, `controller/session_manager.go:68-92`). A turn's result, events, logs and approvals are readable by anyone who may read Tasks in the namespace. Only AHP turns are hidden from people who don't own them, on every Task and Session route (`api/ahp_privacy.go:35-61`, applied across `api/server.go:465-495`).
- **No owner.** Approvals go to whoever holds `update` on `tasks/approvals`, except permission requests, which go to the Task's verified requester (`api/approval_handlers.go:219-222`). A scheduled Task that Orka copies has no person behind each run.
- **Memory is namespace-wide.** Memory records carry `AgentName` as provenance only, recall filters come from the model's arguments, and listing is by namespace (`tools/memory_tools.go:94-152`, `store/sqlite/memory_store.go:114-119`).

### What a prototype on kind showed

A prototype on a kind cluster built a Teammate from these primitives alone: an Agent with a remit and memory tools, `delegate_task`, one monitor command, a digest as a Task result read back by a scoped ServiceAccount, a schedule waking a Session the CLI created, and two channels, the CLI and a gateway binding. It worked end to end and found these gaps:

- **Channels can't share a Session.** Gateway ingress refuses a Session that Tasks own, and two bindings can't share one (`store/sqlite/gateway_store.go:329-345`). A CLI or scheduled Task on a binding's Session doesn't fail: every Session preparation error other than a configuration mismatch requeues it (`controller/acp_dispatcher.go:7340-7342`), so it retries until someone cancels it.
- **The agent can't tell who said what.** Sender and channel are stored with each Session message, but the transcript replayed to the agent keeps only role, an optional name and content (`controller/acp_session_transcript.go:65-70`, `controller/acp_dispatcher_session.go:1058-1063`), not the channel or whether the sender is the owner.
- **No way in to Orka's API from a turn.** An HTTP Tool pointed at the in-cluster API is refused as a private endpoint (`controller/tool_controller.go:274-297`), as it should be outside test fixtures, and a runtime holds no API credential by design.
- **No way to message a running agent.** `send_message` and `check_messages` are for sibling children (`tools/send_message.go:33-37`), and no public route posts a message to a Session. Gateway Sessions can't be read through the Session API (`api/handlers.go:1363-1364`).
- **Queueing a monitor command needs `patch` on the monitor**, which also lets the caller rewrite its spec (`api/external_authorization.go:218-220`).
- **Codex needs read intent to narrow its native tools** (`controller/acp_agent_configuration.go:221-232`); otherwise every native tool must be allowed.
- **Nothing ties a chat sender to an owner's delegation.** A binding has only `senderPolicy`, and an adapter that provisions bindings with `senderPolicy: all` admits anyone in the conversation (`api/gateway/v1alpha1/gateway_types.go:339-345`).
- **No durable digest and no Teammate-wide pause.**
- **One repository per Task and one watched namespace per controller** (`api/v1alpha1/task_types.go:1179-1232`; `--watch-namespace`).

### Facts the design has to respect

These come from #1662 and #1664 and still hold:

- **Subset checks need a transaction.** A child is checked against its parent's `tctx` only when the parent has `spec.transaction` (`tools/transaction_context_authorization.go:50-52`).
- **`create_agent` isn't bounded by the creating Agent's ceiling** (`tools/create_agent.go:310-479`), and `maxConcurrentChildren` doesn't hold for children created together (#1389).
- **Monitor commands have no actor identity.** Comment and label commands are checked against the commenter's repository permission, and bot and App comments are dropped (`api/github_comment_commands.go:77`); API commands record no caller. Any command whose source isn't the monitor's own policy counts as a person's: it resets review-failure backoff (`controller/repositorymonitor_review_backoff.go:225-235`) and clears a parked repair (`controller/repositorymonitor_preflight.go:264-276`), and `resume` lifts a person's `stop` (`controller/repositorymonitor_repair.go:209-252`).
- **The namespace is the information boundary.** Memory, Tools, Sessions and RBAC are namespaced, and a namespace is a controller installation (#630).
- **`orka.gateway.v1` is strict.** It rejects unknown fields, so anything an adapter must send or receive differently needs a new protocol version.

## Decision

### 1. A thin resource

#### 1.1 Resource, not recipe

`Teammate` is a namespaced kind in `core.orka.ai/v1alpha1`. A resource is needed because:

- a Teammate's authority must attach to something only its controller creates (its turns);
- references must be checked against each other in one place;
- approvals need an owner to route to;
- the Session must be private and outlive any one Task.

It stays thin. It references what its author wrote, and owns only two things:

- **References:** an Agent, a ServiceAccount, RepositoryMonitors, Agents for Task templates, Tools, GatewayBindings and a charter.
- **Owned objects:** its turn Tasks and its Sessions. It also writes an `ExternalEffect` record for each action, labelled with the Teammate but not owned by it, so deleting the Teammate never deletes an effect that is still in flight (13).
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
  owner:                                # immutable; same form as Task spec.requestedBy
    issuer: <issuer>
    subject: <subject>
    username: <username>
  agentRef: {name: <agent>}             # persona, model, runtime, ceiling; this Teammate's alone
  serviceAccountName: <sa>              # the subject of every authorization check; immutable
  identity: {github: App}               # App only in this record (12.1)
  charter:                              # the remit, rendered into every turn as operator text
    configMapRef: {name: <configmap>, key: charter.md}
    digest: sha256:<digest>
  accountableFor:
    monitors: [<monitor>]               # no two Teammates may claim the same monitor
  purview:
    monitors: [<monitor>]               # monitors it may read and command
    tools: [<tool>]                     # extra read-only Tools its turns may use
    turnWorkspace: {monitor: <monitor>} # optional read-only checkout for its turns
    taskTemplates:                      # the only Tasks it can start
      - name: <template>
        agentRef: {name: <agent>}
        repository: {monitor: <monitor>}
        workspace: {intent: read}       # read | write
        timeout: 20m
    maxActiveTasks: 3
    commitAuthor: {name: <bot name>, email: <bot email>}  # write templates only; no sign-off, no signing key
  autonomy:
    default: Propose                    # Observe | Propose
    classes:
      monitor.review: ActAndReport
  channels:
    home: {api: {}}
    maxMessagesPerSenderPerHour: 30
    delegates:                          # one entry per person or agent
      - name: <delegate>
        principals:                     # every identity this delegate reaches the Teammate through
          - {issuer: <issuer>, subject: <subject>}
          - gateway: {name: <gateway>, accountId: <account>, contextId: <conversation>, senderId: <sender>}
            audience: Direct            # the owner's statement that only this person reads the conversation
        may: [Instruct]                 # Instruct | Decide; Decide only through an API principal
        ceiling: Propose                # a message through a gateway principal is capped at Propose regardless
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
  digest:
    schedule: "0 8 * * 1-5"
    timeZone: UTC
  notify:
    webhookURL: <url>                   # optional; signed Task webhooks for turns and decisions
  suspend: false
status:
  conditions: []                        # Ready, Suspended, Stopped, Demoted, ChannelsReady
  session: {name: <session>, epoch: 3}
  effectiveAutonomy: []                 # class, level, and the cause of any demotion
  cappedSenders: []                     # principals, each with the lowest ceiling its messages carried, that cap turns until the owner clears them
  instructedBy: []                      # principals that instructed, until the owner clears them
  lastRestore: {}                       # by, at, note digest, and which lists and demotions it cleared
  delegatesChangedBy: {}                # who last changed the delegates, and when
  pending: {decisions: 1}
  lastWakeTime: <time>
  nextWakeTime: <time>
  lastDigestTime: <time>
```

Status carries names, counts, times and digests. It never carries message text, action arguments, Secret values or tokens.

### 2. Owner, delegates and accountability

#### 2.1 Owner

`spec.owner` is a verified principal in the same form as `spec.requestedBy`: an OIDC or context-token issuer and subject, or, once ADR 0090 lands and its sign-in sessions reach the Teammate routes, issuer `https://github.com` with the numeric user ID that 0090 stamps. It is required and immutable. Changing the owner means creating a new Teammate, so no level, delegation or pending decision carries over to a person who never granted it.

The owner receives digests, questions and stop notices. The owner decides held actions, acknowledges concerns, and can suspend, resume and read the Teammate's whole conversation.

#### 2.2 Who may create one

Orka ships admin and viewer roles for `teammates` and leaves the kind out of the API editor role, as the proposed ADR 0079 does for `TokenBudget`. Only the admin role carries `use` on `teammates`. A ValidatingAdmissionPolicy, using the CEL authorizer as ADR 0039's `use` policies do, refuses a create or an edit unless the caller may:

- `impersonate` the named ServiceAccount, because naming it lends its permissions to the Teammate's actions (3.1);
- `use` the named Agent and every template's Agent, checked even when `--agent-use-authorization-enabled` is off, as ADR 0090 does for sign-in sessions.

On an edit it checks only references that changed, as the Agent `use` policy does with its previous Agents (`config/agent-use-policy/agent_use_policy.yaml`), so an edit to delegates alone needs neither grant.

A second policy, with `Teammate` as its `paramKind` as #1671's hold policy uses `WorkHold`, `parameterNotFoundAction: Allow` so a namespace without Teammates is untouched, and `failurePolicy: Fail`, denies every write to a `core.orka.ai` or `gateway.orka.ai` object by a request whose `userInfo.username` is a Teammate's ServiceAccount, and every write to a Teammate's status by anyone but the controller. It also refuses an edit to `spec.channels.delegates` or `spec.autonomy` from any request whose user is a principal of a current or proposed delegate entry, so no delegate can rename itself out of 4.3's lists, move its principals, or raise its own ceiling. The policy can match only a Kubernetes username, so this is defence in depth: the approval bar rests on the principals 4.3 and 5.3 record, which no edit removes. The owner's `PUT .../delegates` route and admins who aren't delegates are unaffected. The Kubernetes API is the other way to use the ServiceAccount's RBAC, and this keeps it from skipping the gate (3.1).

The first policy also refuses a `GatewayBinding` with `teammateRef` unless its writer may `use` that Teammate (`teammates`, verb `use`, resource name the Teammate's), so nobody who can write bindings can open a channel to a Teammate without that grant. A Teammate is not Ready unless these policies and their bindings exist.

#### 2.3 Delegates

The owner lists who else may talk to the Teammate in `spec.channels.delegates`, one entry per person or agent:

- `principals` lists every identity that delegate reaches the Teammate through: verified API identities (issuer and subject, or a ServiceAccount username) and gateway senders in one conversation (gateway name, account ID, context ID and sender ID). A gateway principal also carries `audience: Direct`, the owner's statement that only that person reads that conversation (6.6). Authorship, ceilings and the self-approval rule (4.3, 5.3) key on the entry, not the principal, so instructing through chat and approving through the API count as the same person. The owner lists each person once; Orka can't tell that two entries are one person. Admission refuses a principal listed in two entries, and the owner's own principal in any entry.
- `may` holds `Instruct` (send messages that start turns), `Decide` (decide held actions in classes outside 4.4), or both. The default is `Instruct`. A delegate decides only through an API principal, because deciding goes through the API (5.3).
- `ceiling` caps the level of any action taken in a turn this delegate's messages reach (4.3). It defaults to `Propose`. A message through a gateway principal is capped at `Propose` whatever the entry's ceiling, because nothing checks a chat sender's own authority.
- An action taken at `ActAndReport` in a turn this delegate's messages reach, or at any time after this delegate has instructed the Teammate until the owner restores (4.5), also needs the SubjectAccessReview of each of the delegate's API principals, so a delegate can't borrow the ServiceAccount's authority. An OIDC principal is reviewed as user `<issuer>#<subject>`, the user form Agent `use` reviews use (`api/agent_use_authorization.go:82-93`), but with no groups, because the gate reviews recorded principals outside any request. A GitHub principal is reviewed as `github:<numeric id>`, as ADR 0090 reviews sessions. Rights granted only through a group therefore fail closed.

The owner is implicitly a delegate with every right and no ceiling below the Teammate's own levels. A principal that is neither the owner nor a delegate is refused before anything is stored.

The delegate list belongs to the owner, within a bound the admin sets. The owner changes it through `PUT /api/v1/teammates/:name/delegates`, which the API checks against the owner's identity and writes to the spec; an admin can also edit it. Each change records the editor and time in `status.delegatesChangedBy`. Nobody else can add a delegate. An API principal counts only while an admin has also granted it `get` on `teammates/messages` for this Teammate, so the admin limits who can ever share the Teammate's information, and the owner picks from those.

Every delegate shares the Teammate's information environment. Anything the Teammate has read or been told can reach any channel it answers. Name as delegates only principals who may see everything the Teammate sees. Compartments inside one Teammate are left to #1664's memory-scope record.

#### 2.4 Accountability

`spec.accountableFor.monitors` names the monitors this Teammate is the one responsible actor for. When two Teammates in a namespace claim the same monitor, the one created first (then the lower name) keeps it and the other is not Ready, with a condition that names the conflict. Admission policies can't see other objects, so this is a Ready check, not an admission refusal. Every piece of monitor work therefore has one accountable Teammate and one accountable person. Action classes that command a monitor require it in `accountableFor` (4.2). Other Teammates may still read it.

### 3. Purview

#### 3.1 Layers, deny wins

Every read and every action passes all of these, and any one refuses:

1. **RBAC.** `spec.serviceAccountName` is the subject of a SubjectAccessReview for each read or action, with the resource names the equivalent REST route uses: for example `create` on `tasks` and `use` on `agents/<agent>` for a template. For a monitor class the gate checks only `create` on `repositorymonitors/commands` for `<monitor>`. The REST route also needs `create` on its `runs` and `patch` on the monitor (`api/external_authorization.go:218-220`), but `patch` would let the holder rewrite the monitor's spec, and the gate needs neither, so a Teammate's Role never holds them. The ServiceAccount exists only to be checked. The Teammate controller never mints a token for it, and nothing in a turn holds one. The API refuses every route except `GET` to a caller authenticated as a Teammate's ServiceAccount, and 2.2's second policy refuses its writes through the Kubernetes API, so a token someone mints for it, or a Pod that mounts it, still can't skip the gate. The ServiceAccount must set `automountServiceAccountToken: false`, or the Teammate is not Ready. A Pod can still override that and mount it, so the write denials, not the automount setting, are the control. An error denies.
2. **`spec.purview`.** Monitors, templates and Tools must be listed. RBAC is the ceiling an administrator controls; the lists narrow it for this Teammate.
3. **The Agent's ceiling** (ADR 0048) bounds the turn's tools (3.3).
4. **The action's level** (section 4), including the ceilings of the delegates whose messages the turn carries (4.3).
5. **Stops and budgets** (sections 8 and 11).

#### 3.2 Credentials

The Teammate holds no credential. Its turns run without a forge, cloud or Orka token. Its effects reach the world only through:

- **Monitors in its purview**, which act with their own credential references, as for any monitor command.
- **Tasks from its templates.** Each takes the credential references of the template's monitor and nothing else. It never takes the monitor's commit identity (`spec.commit`), which may name a person, a sign-off and a signing key (`api/v1alpha1/repositorymonitor_types.go:126-148`). A write template commits as `purview.commitAuthor`, a name and email the admin sets for the bot, with no sign-off and no signing key. A repository that requires a sign-off therefore rejects template commits, and work there goes through monitor commands, which keep the monitor's own operator-chosen identity. A template never names a Secret the monitor doesn't already name, and the Teammate's request can't add one. A template's Agent may allow, beyond read-only file tools, only the Tools in `purview.tools`, so a template can't reach a credentialed Tool the owner didn't list.
- **Read-only Tools** in `purview.tools`, which hold their own credentials outside the runtime. The operator vouches that they are read-only by listing them.

Monitor credentials are opaque Secret references, so "the installation's bot" has to be checked, not assumed. With `spec.identity.github: App`, the default and the only value in this record, the Teammate is Ready only while the forge and publication credentials of every purview monitor are GitHub App installation tokens. The controller checks the token's form and that `GET /installation/repositories` accepts it, and checks again whenever a referenced Secret changes. A person's token of any kind (a user-to-server token, a classic or fine-grained personal token) makes the Teammate not Ready, so it never acts through a person's credential by accident. Tasks it starts carry no `spec.requestedBy`, like the monitor's own Tasks, so no path that acts with a requester's link ([ADR 0033](0033-user-connectors.md), ADR 0090) applies to them.

#### 3.3 Tools a turn gets

Every turn declares read intent, with or without a workspace, which is also what lets a runtime such as Codex narrow its native tools (`controller/acp_agent_configuration.go:221-232`). The controller builds each turn's tool policy:

- **Always:** `teammate_read`, `teammate_act`, and `stop_the_line` once #1749 lands.
- **With a turn workspace:** read-only file tools on that checkout.
- **From the purview:** the Tools in `purview.tools`.
- **Memory:** `recall_memory`, plus `remember` and `propose_memory`, which only create proposals people review.
- **On a turn a gateway message started:** `reply_in_conversation`, as for any gateway Task (ADR 0032).

It never offers tools that create Tasks or Agents (`delegate_task`, `create_container_task`, `create_agent`, `cancel_task`), sibling messaging (`send_message`, `check_messages`), forge write tools, publication, `park_until`, or `web_fetch` and `web_search`, which the broker counts as read-only but which are an outbound channel and an untrusted input (#1658).

The Teammate is not Ready while its Agent's ceiling allows any of these. A runtime that sends provider-hosted tools of its own, such as a hosted web search (#1616), has the same outbound channel. Teammate turns and every template Task therefore run only on a runtime whose capability response lists its provider-hosted tools and lists none, because both carry prompts the Teammate wrote. That is a new `providerHostedTools` field in `GET /v2/capabilities`: absent means unknown, and only an explicit empty list admits. The controller checks it at dispatch, when the runtime is up, as well as for Ready where it is known. v2 responses decode strictly (`harness/v2/client.go:873-874`), so a runtime sends the field only when the request asks for it with an opt-in header, as `GET /v2/capabilities` already does for native-session limits and operator access (`workers/acp/supervisor/server.go:540-551`). A controller that doesn't ask, including an older one after a rollback, never receives it, so controller and runtime images can change in either order. A Teammate's Agent must be an ACP runtime Agent; native `type: ai` Agents can't serve one.

Task admission refuses a Task naming a Teammate's Agent unless the Teammate controller created it, and the controller checks the same again when it binds the Task and before each prompt. Task provenance admission protects the labels and owner reference that prove it, as it does for monitor Tasks. So the Agent's persona and memory provenance can't be borrowed.

### 4. Action classes and autonomy levels

#### 4.1 Levels

The levels are #1662's:

| Level | Name | The Teammate may | The person's part | In this record |
| --- | --- | --- | --- | --- |
| 0 | `Observe` | read and report | none | yes |
| 1 | `Propose` | ask for the action | the owner, or a delegate with `Decide` that isn't among its requesters (5.3), approves each one | yes |
| 2 | `Announce` | announce it, then act unless someone objects in a window | may object | after #1751 |
| 3 | `ActAndReport` | act, then report | reads the digest | yes |
| 4 | `ActInAggregate` | act routinely, report exceptions and indicators | periodic review | later |

Admission refuses `Announce` until #1751's mechanism exists, and `ActInAggregate` until a later record defines its indicators (#1162).

#### 4.2 Classes

A class is a closed name that Orka defines, with a JSON Schema for its arguments, a target kind, and an executor in the controller. The executor does the work. The agent never does.

| Class | Effect | Requires |
| --- | --- | --- |
| `monitor.review`, `monitor.fix`, `monitor.fixCI`, `monitor.updateBranch` | a pull request command on a monitor | the monitor in `accountableFor` |
| `monitor.triage`, `monitor.research`, `monitor.plan`, `monitor.implement`, `monitor.decompose` | an issue command on a monitor | the monitor in `accountableFor` |
| `monitor.stop` | stop monitor work on one pull request or issue | the monitor in `accountableFor` |
| `task.<template>` | a Task from that template | the template in the purview |
| `ask` | a question to the owner, with options | nothing; always allowed |
| `propose.<kind>` | a request for something Orka does not do itself: `merge`, `deploymentApproval`, `cloudWrite`, `secretChange`, `rbacChange`, `delete`, `spend`, `widenAuthority`, `resume`, `other` | nothing; always allowed |

There is no `monitor.resume`. A resume lifts a person's stop, so only a person resumes (`propose.resume` asks for one).

Text a turn reads on a forge is untrusted, and an issue or pull request can ask for anything. So a monitor class runs at `ActAndReport` only on an item the monitor already works on for a permitted person, and the gate checks that itself rather than trusting a label's presence:

- `monitor.fix`, `monitor.fixCI` and `monitor.updateBranch` need `repair.enabled` on the monitor, the pull request in its repair scope (`repositoryMonitorPullRequestRepairScope`, `controller/repositorymonitor_inventory.go:1255-1266`), and the fork check that repairs run (`controller/repositorymonitor_repair.go:1052`), since the scope alone checks neither. Where the scope comes from a repair label, the gate runs the label's actor check (`controller/repositorymonitor_repair_labels.go:148`) for the actor who applied it. A monitor with no repair labels puts every reviewed pull request in scope, so on such a monitor these classes are as wide as its repairs already are.
- `monitor.review` needs the pull request in the monitor's targets. With no target labels, every open pull request is a target (`controller/repositorymonitor_inventory.go:1275-1278`), so review is the one write class a monitor without labels allows on any pull request.
- Issue classes need the issue labelled for implementation, and the gate checks the permission of the actor who applied the label, as label commands do (`api/github_monitor_commands.go:546-583`).
- A pull request Orka opened, by a stored publish record, qualifies for every pull request class.

On any other item the class runs at `Propose` at most. #1660's admission hardening strengthens the actor checks this relies on.

`task.<template>` Tasks with `workspace.intent: write` publish only to branches under `teammate/<name>/`, and may open or update a pull request from such a branch. The executor sets the branch and refuses any other. Reads (`teammate_read`), the digest and stop-the-line are not actions and have no level.

#### 4.3 How a level is decided

For each request, the effective level is the lowest of:

- the class's level in `spec.autonomy.classes`, or `spec.autonomy.default` for an unlisted class;
- any demotion in force (4.5);
- the item rule in 4.2, for a monitor class;
- the lowest `ceiling` among the delegates whose messages the turn carries.

`spec.autonomy.default` may only be `Observe` or `Propose`, and defaults to `Propose`. A class a later Orka release adds therefore starts at `Propose` or below on every existing Teammate.

A delegate's ceiling has to follow their words, not only the turn their message started, or the next scheduled turn would act on a chat colleague's request at full level. Their words outlive the window, too, in the Teammate's own replies and handovers. So when a message through a principal of a delegate entry starts a turn, the controller adds the principals of that entry to `status.cappedSenders` before the prompt is sent, each with the ceiling the message carried (the entry's `ceiling`, or the lower of it and `Propose` through a gateway principal), and they stay there until the owner clears the list with `POST /api/v1/teammates/:name/autonomy/restore` (4.5). It adds them even when that ceiling caps no class yet, so raising a class later doesn't lift the cap on words already given, and a principal already listed keeps the lowest ceiling recorded for it. Before each prompt is sent, the controller records the turn's sender set on the turn Task: the senders in its replay window plus everyone in `status.cappedSenders`. The turn's ceiling is the lowest ceiling in that set. For each principal other than the owner, that is the lowest of the ceilings its messages in the window carried, the ceiling recorded for it, and its current entry's. With no current entry, it is the lower of the first two, or `Propose` when neither exists. A turn whose set holds only the owner, or only ceilings at or above every class's level, has no extra ceiling.

Who asked for something must outlive the window too, for 5.3's approvals and 5.2's access checks. So when a delegate's message, through any of its principals, starts a turn, every principal of that delegate's entry is also added to `status.instructedBy`, whatever its ceiling, until the owner clears it. `cappedSenders` bounds levels; `instructedBy` records authorship. Both record principals, not entry names, so removing or renaming an entry, or moving a principal to another entry, leaves the recorded principals in place; and a principal is treated as recorded when any principal in its current entry is.

So one capped message caps every turn, across windows and rotations, until the owner restores. That is deliberate: the owner decides when a colleague's request has been dealt with.

Ceilings bound levels, not information: what a delegate said still shapes what the Teammate knows (2.3).

#### 4.4 Classes pinned to asking

`propose.*` and `ask` never execute anything. In this record, merges, deployment approvals, cloud writes, Secret and RBAC changes, deletes, spend, widening the Teammate's own authority, credential release and disclosure across a compartment have no executor. The only thing a Teammate can do about them is ask, and the person acts outside the Teammate. Orka still never merges ([ADR 0082](0082-owned-pull-request-loop.md) 1.1).

A later record that adds an executor for any of these must keep it at `Propose` or below, decided only by the owner, never by a delegate with `Decide`.

#### 4.5 Demotion and promotion

- **Demotion is automatic and immediate.** Every class drops to `Propose` when:
  - a concern is raised by or about the Teammate (#1749);
  - the configuration digest of its Agent changes: the Agent's spec, its ceiling, Tools and skills, and the Provider and AgentRuntime it names;
  - its charter digest changes.
  
  A `task.<template>` class drops to `Propose` when its template Agent's configuration digest changes, so a read-only template can't quietly gain a write Tool. A declined action drops its class to `Propose` for that target, so a request a person turned down can't come back at full level in the next turn. Later slices add an upheld objection (#1751), a reverted action and a reply-gate hit (#1658), for the affected class. Each demotion is recorded in `status.effectiveAutonomy` with its cause and time.
- **Promotion is a person's decision.** Only the owner may call `POST /api/v1/teammates/:name/autonomy/restore`, never a principal of any delegate entry and never an admin acting for someone else. It takes a note and says what to clear: the demotions in force, `status.cappedSenders`, `status.instructedBy`, or all of them. The controller appends each restore to the Teammate's Session as a controller-written record with the owner's note, so every restore stays in the owner's history, and keeps the latest in `status.lastRestore`: who, when, the note's digest and what was cleared. The note's text never enters status (7.6). Only the controller writes a Teammate's status; 2.2's second policy refuses status writes by anyone else, so nobody can clear these lists around the route. Raising a level means editing `spec.autonomy`, which needs the admin role (2.2).
- **A Teammate can't raise its own level.** Its turns have no route that edits a Teammate, its ServiceAccount must hold no write on `teammates` (Ready is false otherwise), and no class edits a Teammate.

Whether levels should also be bounded by a shared, namespace-wide policy object is left open (open question 1). #1377's namespace policy bound caps every level once it exists.

### 5. The action gate

#### 5.1 The tools

`teammate_read` and `teammate_act` are brokered built-in tools. The broker offers them only to a Teammate's turn Task, proven by exact Task UID against the turn the controller recorded, as `reply_in_conversation` requires exact gateway ownership (`docs/development/gateway-protocol-v1.md`, "Gateway-only agent tool").

**`teammate_read`** answers typed queries:

- the Teammate's own journal (7.3);
- its own conversation, including retained epochs, since transcript search refuses gateway-type Sessions;
- Tasks it started, with their results;
- items, readiness and recent events of purview monitors;
- its pending decisions;
- the attention view for its purview.

Each query runs the SubjectAccessReview of the equivalent `GET` route as the ServiceAccount. Results are projections, as MCP results are (ADR 0043): no environment values, Secret references, transaction metadata or runtime identifiers. They are redacted with `redact.SensitiveText` and framed as untrusted where they carry text from a forge or an agent.

**`teammate_act`** takes `{class, target, arguments, reason, sourceRefs}`. Each class's schema carries its enums and bounds. `Execute` checks them again, because the schema is guidance and not a trust boundary.

#### 5.2 What the gate does

Each step fails closed. The gate handles one request at a time per Teammate, including the executions approvals start (5.3):

1. **Eligibility.** The calling Task is the Teammate's current turn, and the turn is running.
2. **Schema.** The arguments must match the class schema.
3. **Stops.** None of these may be in force: Teammate `suspend`, an open concern, the Agent paused (#1161), an engaged hold (#1671). For a monitor class, the monitor must not be suspended, and the item must not be stopped, carry a pause or protected label, or be held for a person.
4. **Purview.** The SubjectAccessReview as the ServiceAccount passes, the target is in `spec.purview`, and `accountableFor` covers a monitor class. At `ActAndReport`, the SubjectAccessReviews pass too for every API principal in `status.instructedBy` or among the senders, other than the owner, of messages in the turn's replay window, whether or not a current entry still lists it, and for the API principals of every delegate entry that holds one of them (2.3).
5. **Caps.** For a `task.*` class, `maxActiveTasks` and the Teammate's budget hold (8.3).
6. **Level.** Compute the effective level (4.3).
7. **Record.** Create an `ExternalEffect` of kind `teammate.<class>`, labelled with the Teammate. Its ID derives from the Teammate UID, the turn Task UID and the broker's operation ID, and it holds the request digest. A replayed call finds its record and returns the same receipt. A failed write refuses the action.
8. **Act by level.**
   - `Observe`: refuse.
   - `Propose`: hold for a decision (5.3).
   - `ActAndReport`: execute.
9. **Answer.** Return a receipt: `executed` with the monitor command ID or Task name, `held` with the decision ID, or `refused` with a reason code. The reason code uses ADR 0050's refusal format once that proposal (#977) lands.

Executing re-runs steps 3 to 6 immediately before the effect, using the same internal path as the REST route. The effect then moves to `Succeeded`, `Failed` or `OutcomeUnknown`, and an unknown outcome is never retried by itself. Every executed action posts a controller-written notice to the home channel, with the class, the target and the receipt, so `ActAndReport` reports from its first use, before the digest exists.

#### 5.3 Held actions

A held action is an approval of kind `action`, written as the execution events that already back approvals (`events/execution_event.go:48-52`) on the turn Task that asked. The canonical request is stored with the approval request, outside the preview people see, as a brokered approval keeps its exact action; the `ExternalEffect` binds its digest, and execution uses the stored request only when the digest matches. The request is stored resolved, with what its names pointed to when it was held: the UIDs of the monitor and of each Agent it names, the repository's forge ID, the App installation that 3.2's check found, and the configuration digests of the template and its Agent. Execution refuses, and the approval expires with a reason, when any of them has changed, so an approval never runs against a target or configuration its approver didn't see; the Teammate can ask again with a fresh preview. A rotated installation token is not a change. A held action therefore appears in:

- `GET /api/v1/approvals` and the attention view;
- the dashboard and `orka task approve` and `decline`;
- approval webhooks (ADR 0053);
- the MCP server's approval tools.

These rules differ from today's approvals:

- **Who decides.** Only the owner, or a delegate with `Decide` through one of its API principals, may approve. Each held action records its requesters, snapshotted when it is held: every principal of the delegate entries whose messages are in the requesting turn's replay window, plus every principal in `status.cappedSenders` and `status.instructedBy` (4.3). No recorded principal, and no principal that shares a current entry with one, may approve it, so nobody approves their own request, however many turns or rotations later it comes back. At decision time the approver is also checked against `status.cappedSenders` and `status.instructedBy` as they are then, so a delegate who instructs after an action was held can't approve it either. That is strict on purpose: once a delegate has instructed the Teammate, it decides nothing until the owner restores, because Orka can't tell which later request their instruction led to. The approver must also pass the action's SubjectAccessReview themselves, so an approval never lends the ServiceAccount's authority to someone without it. Anyone authorized to decide approvals may decline.
- **Decidable after the turn.** An action approval stays decidable after its turn Task ends, as a parked sign-off does (`api/approval_handlers.go:248`), until its deadline: 72 hours by default, at most 14 days. The turn Task is kept while a decision is pending.
- **Exactly once, and checked again.** Approval executes the stored request exactly once through its `ExternalEffect`. Execution waits its turn at the gate and re-runs steps 3 to 6 first, so an action whose class has since dropped to `Observe` is refused, not run. A request that no longer passes is not executed, and the Teammate is told why.
- **Expiry.** An expired or declined action never runs. Suspension, a concern and an Agent pause expire every undecided action, rather than leaving it to be approved later. An installation hold follows #1671: nothing can be approved while it is engaged, and after release every check re-runs before anything executes.
- **Notice.** The decision wakes the Teammate (8.1).

#### 5.4 A Teammate's commands carry no person's override

A monitor treats any command whose source isn't its own policy as a person's (Context). A command the gate submits is recorded as a `CommandEvent` with source `teammate` and the Teammate's namespace and name as its author, so the monitor shows who asked. `teammate` is a third source beside a person's and the monitor's own policy. It counts as a person's for nothing: the predicates that grant a person's overrides (`repositoryMonitorCommandResetsReviewFailures`, `repositoryMonitorCommandClearsRepairPark`, the `resume` path that lifts a stop, and ADR 0082's episode restart once it lands) return false for it. Paths that apply only to the monitor's own policy commands don't apply to it either. On every installation, these predicates grant a person's override only to the API, comment and label sources, so a source a release doesn't know, `teammate` included, counts as a person's for nothing (slice 2). A Teammate can ask for work on a pull request; it can't undo a brake that the loop or a person applied.

### 6. Channels: one inbox, one state

#### 6.1 The model

Every message to a Teammate is an inbox entry with:

- its channel (a gateway binding, or the API);
- its sender, as the channel authenticated them;
- the sender's standing with this Teammate (owner or delegate, with the delegate's ceiling);
- its text, and an idempotency key.

Every channel feeds one queue and one conversation. The Teammate has one identity, one Session (section 7) and one journal, whichever channel a message came from.

The inbox reuses the gateway's rules (ADR 0012, ADR 0020):

- an entry is stored before it is acknowledged;
- a repeated idempotency key is recognized, not run twice;
- message text lives in the Session, never in a Task;
- one turn runs at a time, oldest message first;
- the final reply is delivered to the channel and conversation the message came from, with a stable delivery ID.

A queued message is re-checked before its turn starts, as queued AHP messages are (ADR 0065). A sender no longer listed as a delegate, or no longer on the binding's allowlist, gets no turn, and an API sender must still pass the SubjectAccessReview for `create` on `teammates/messages` as the same review user the route used (6.3).

#### 6.2 Where the inbox lives

Every turn starts from an inbox entry: a message from a channel, or a wake from the schedule, the digest schedule or an event. Entries are records of the gateway event family, which every storage adapter serves (`GatewayEventStore` is part of the mandatory contract, `pkg/storage/v1/provider.go:66`):

- **Every entry carries the Teammate's identity.** The Teammate's UID and name fill the gateway and binding identity fields of every entry, chat included, with a fixed generation, and `orka.teammate.v1` is the protocol. The Teammate handler fences entries on the Teammate's UID only, never its generation, because every delegate edit bumps the generation and the gateway dispatcher expires events whose gateway generation moved (`gateway/service.go:1002`); delegates are re-checked before each turn instead (6.1). The store derives a gateway Session's owner from each event's own gateway and binding identity and refuses any other owner (`store/sqlite/gateway_store.go:323-345`). So when every entry for a Teammate carries the same identity, they all land in one Session that only the Teammate's entries can reach, with no change to how the store admits events.
- **An API message or a wake** has the channel as its account and the Teammate as its context.
- **A chat message** is matched to its `teammateRef` binding when the adapter's event arrives, then admitted under the Teammate's identity like any other entry. The adapter's gateway, binding, account, context, thread, sender and reply target go into the entry's metadata. Its external event ID is prefixed with the binding's UID, so deduplication still works per binding.

One dispatcher claims every entry. The gateway service already claims the next event in a namespace with no protocol or gateway filter (`gateway/service.go:801`), and expires an event whose Gateway doesn't exist (`:990-993`). It therefore checks `protocolVersion`, which every entry already stores, before it resolves a Gateway, and hands `orka.teammate.v1` entries to the Teammate handler. That handler creates the turn under the same claim and lease rules, and records the turn Task on its entry, as gateway turns are.

A terminal projection writes the reply into the Session together with a `GatewayDelivery` (`pkg/storage/v1/gateway_types.go:133-138`), which carries its own gateway fields (`:177-191`). A chat message's delivery, final or interim (`reply_in_conversation`, ADR 0032), names the adapter's gateway, binding, context and reply target from the entry's metadata, so the delivery worker delivers it to that adapter as today. For an API message or a wake there is no adapter to deliver to, so its delivery is written already in a terminal, delivered state, with the Teammate messages route as its only reader, and the delivery worker skips deliveries that name a Teammate.

A Teammate's Sessions are therefore gateway-type Sessions owned by the Teammate's identity. An event an adapter sends through a binding without `teammateRef` keeps its own gateway identity and can't reach them. The paths that already skip gateway Sessions skip them too: the general Session API (`api/handlers.go:1292`, `:1363`), transcript search (`api/task_transcript_search.go:61-66`) and scheduled consolidation, which reads only `task` and `chat` Sessions (`store/sqlite/memory_consolidation_runs.go:346`).

The API resolves a Task's owner from its entry the same way, by protocol. Today it treats a Task recorded on a gateway event as gateway-owned and answers 404 unless a Gateway with that event's name and UID exists (`api/task_access.go:190-282`), on REST and MCP routes alike, since MCP replays them (the decision route checks at `api/approval_handlers.go:103`). The in-process decision path AHP uses refuses gateway-owned Tasks outright (`:185-189`). So the API checks the entry's `protocolVersion` first: `orka.teammate.v1` resolves to the Teammate, checked by its UID, and gets 6.5's rules on every REST and MCP route, lists and decisions included; a protocol the API doesn't know answers 404.

There is one fallback. If the slice that first admits entries finds a field it can't fill faithfully, or that the store refuses a delivery created in a terminal state, Teammate entries become an optional record family announced through `ProviderInfo.Capabilities`, as ADR 0067 allows, and a Teammate on an adapter without it is not Ready. Message text never moves into a Task.

#### 6.3 Adapters live out of tree; core defines the contract

Core has two entry points. Both land in the same inbox.

- **`orka.gateway.v1`, for platform adapters** such as a chat surface. These stay out of tree. A `GatewayBinding` gains an optional `teammateRef`, exclusive with `agentRef`. With it:
  - the binding's Agent and Session come from the Teammate, so `session` must be unset;
  - `senderPolicy` must be `allowlist`;
  - `match.contextId` and `match.senderId` must be set, so one binding is one person in one conversation;
  - the binding must match a gateway principal of a delegate entry exactly: gateway, account, context and sender. The delegate entry, not the binding, says the conversation is direct (`audience: Direct`), so the person whose information is disclosed decides which conversation may receive it (2.3);
  - the delegation check runs on every admitted event, not only when the binding is written, and an event that fails it creates no entry;
  - its writer must be allowed to `use` the Teammate (2.2).

  Chat channels sit behind their own flag, `--teammate-chat-enabled`, off by default.

  The adapter protocol doesn't change.
- **The messages route, for direct callers:**
  - `POST /api/v1/teammates/:name/messages`, with `{text, idempotencyKey}`;
  - `GET /api/v1/teammates/:name/messages?after=<id>`.

  The sender is the authenticated caller. For a Kubernetes token caller, the route's `create` and `get` on `teammates/messages` run as SubjectAccessReviews, as for any route. Route reviews today run only for such callers (`api/external_authorization.go:364-366`), so for OIDC and context-token callers the route runs the same reviews through the delegate check instead, as user `<issuer>#<subject>` with no groups (2.3): the caller must be the owner, or a delegate principal that passes the admin's `get` grant (2.3) and, to post, `create` on `teammates/messages`, which is reviewed again before the queued turn starts (6.1). Either way the delegate check runs. Beside it are `GET /api/v1/teammates/:name` (status and pending decisions), `GET .../digest` (10.1), `POST .../suspend` and `.../resume`, which the owner or a caller with `update` on the Teammate may use, and `POST .../autonomy/restore`, which only the owner may use (4.5). The `orka teammate` commands (`send`, `messages`, `status`, `digest`, `suspend`, `resume`, `restore`) are thin clients of these routes. So are three new MCP tools, each replaying its routes as ADR 0043 requires: `send_teammate_message`, `list_teammate_messages` and `get_teammate`.

#### 6.4 Replies and the home channel

- A turn started by a message answers on that message's channel. Interim updates (ADR 0032) also go only there.
- A turn started by the schedule or an event has no originating channel. Its digest, questions and notices go to `spec.channels.home`. In this record that must be the API channel, because `orka.gateway.v1` can't send a message that doesn't answer an admitted event. `spec.notify.webhookURL` is copied onto turn Tasks with `task.approval_requested` and `task.approval_resolved`, so an external manager agent is told when to read.

#### 6.5 Who reads what

- The owner reads the whole conversation.
- A delegate reads its own messages and the replies to them, nothing else.
- Turn Tasks get the privacy AHP turns get today, on every Task route: result, events, stream, logs, approvals, artifacts and the MCP tools over them (`api/ahp_privacy.go`, applied across `api/server.go:465-495`). Only the owner, and a delegate for the reply to their own message, can read them; an approval's decider sees the held action. The Task objects themselves carry no message text (6.2).
- Tasks a Teammate starts from templates are ordinary Tasks. The Teammate writes their prompts, so what it puts there is visible to anyone who may read Tasks in the namespace. The charter should say so, and a Teammate whose knowledge must stay private to its owner belongs in its own namespace (7.4).

#### 6.6 Why most of this can come before the reply gate

#1662 asks that nothing be built before the reply gate (#1658) and comment-command admission hardening (#1660). Those guard a reply that lands where people other than the asker read it, and a command that arrives as comment text. The slices add neither:

- **API replies** go only to API callers who are the owner or listed delegates, who share the Teammate's information environment by the owner's choice (2.3).
- **Chat replies** go only to a conversation that a delegate entry, owned by the owner, names and marks direct, and that a binding pins to that one person (6.3). That is the owner's explicit, recorded statement, not a convention, and the delegation check on every event keeps anyone else from reaching the Teammate. Orka can't yet verify it: adapters don't report who reads a conversation (#1664 lists reported visibility as a later gateway extension), and a conversation can gain members after the owner made the statement. So chat ships behind its own flag, a shared room is refused outright, and reported visibility replaces the owner's statement once adapters send it. Whether this departure from #1662's order is acceptable is open question 9.
- **The forge.** The Teammate posts nothing on a forge itself. Its forge effects are monitor commands and template Tasks, which publish through the same paths monitor work publishes through today.
- **Commands** come from the gate, never from comment text, and 4.2's item rule keeps forge text from choosing what runs at `ActAndReport`.

### 7. Continuity and memory

#### 7.1 One Session at a time, in a chain

A Teammate has one active Session, its current epoch, named `tm-<name>-<uid8>-<epoch>`. Every turn is a Task the Teammate controller creates for one inbox entry, with `sessionRef` set to that Session, `throughMessageId` and `promptIncluded`, as gateway turns do, so message text stays out of the Task. One turn at a time holds the Session lock.

The replayed transcript gives every message a controller-written header with its channel, the delegate entry it matched and its standing (owner or delegate), so the agent can tell who said what. A display name an adapter supplies is text like the message itself: it is bounded, escaped and kept inside the untrusted part, never in the header, so a sender can't impersonate the owner by choosing a name.

Task admission refuses a `sessionRef` that names a Teammate Session unless the Teammate controller created the Task, and the controller checks the same again when it takes the Session lock. A Task that reaches a Session another source owns, a Teammate's or a gateway binding's, fails with a reason that names the owner instead of requeueing, which also fixes the retry loop the prototype found. So nobody can write into a Teammate's history. A Teammate Session is never a publication Session: turns never write, so the lineage failure ADR 0082 describes for shared write Sessions can't arise. Template Tasks run without a Session in this record.

#### 7.2 Compaction by rotation

The replay bound (`maxMessages`, 128 KiB) is the working window. When the transcript reaches `continuity.rotateAtMessages` (default 40), or its first turn is older than `continuity.maxAge` (default 7 days), the controller runs a handover turn. The agent returns a schema-versioned handover:

- a summary;
- open commitments;
- the message IDs it still owes an answer;
- at most 8 KiB in total.

It is sanitized, and the controller refuses it when a credential detector (`redact.SensitiveText`, `security.LooksLikeSecret`) would change it.

The controller then starts the next epoch with an opening message it writes itself:

- the charter digest;
- the journal (7.3);
- the handover, marked as written by the agent and framed as untrusted.

Earlier epochs are kept for `continuity.retainEpochs` (default 4), then deleted. Session names are never reused ([ADR 0067](0067-code-comment-decisions-storage.md), "Deleted Session names are never reused").

#### 7.3 The journal

The journal is the Teammate's working state. The controller renders it, at the start of every turn, from records that already exist:

- its `ExternalEffect` records and their outcomes;
- its pending decisions;
- Tasks carrying `orka.ai/teammate=<name>`;
- the monitor `CommandEvent` records it authored;
- demotions and concerns;
- the time of the last digest.

It is an index of IDs, kinds, states and ages, never raw forge or agent text. The agent pulls detail through `teammate_read`, as the proposed ADR 0078 has monitor Tasks pull detail from files (#1532). Because it is rebuilt from records each time, a lost transcript costs conversation, not the state of the work.

#### 7.4 Durable knowledge

`remember` and `propose_memory` only create proposals. The owner reviews them; anyone else with the review permission can too, under ADR 0051's rules.

Long-form project knowledge, such as an agent-maintained wiki (#1542), reaches a Teammate as a read-only Tool in `purview.tools`, like any other Tool.

Applied memory is namespace-wide. A Teammate's namespace is therefore its information boundary, as it is for memory, Tools and RBAC today. A Teammate whose knowledge must stay private to its owner belongs in a namespace of its own, which today means its own installation (#630).

#### 7.5 Consolidation doesn't read Teammate Sessions

Scheduled consolidation (ADR 0051) reads only `task` and `chat` Sessions, so it never reads a Teammate's gateway-type Sessions (6.2), and ADR 0051 needs no change. Consolidation scoped to one Teammate, reviewed by its owner, is left to a later slice.

#### 7.6 What never enters memory or status

Secrets and raw tokens never enter a message the Teammate writes, the journal, a handover, a proposal or status:

- the credential detectors refuse such text where the Teammate writes it;
- action arguments never carry a Secret value, only names from the purview;
- status holds only names, counts, times and digests.

### 8. Wakes

#### 8.1 What wakes a Teammate

- **A message:** at once, in order.
- **The schedule:** `wake.schedule` in `wake.timeZone`. Ticks follow scheduled Task rules: no overlap, a starting deadline, and missed ticks skipped, never replayed.
- **The digest schedule:** a digest turn (10.1).
- **An event:**
  - a decision on one of its held actions;
  - a Task it started reaching a terminal phase;
  - a monitor command it queued finishing or being blocked;
  - an acknowledged concern, queued once the suspension it caused lifts.

At most one wake waits at a time. An event wake carries a controller-written list of the events since the last turn: kinds and IDs only.

#### 8.2 One turn at a time

A Teammate runs one turn at a time, so its actions, its queue and its Session never race each other. That also makes `maxActiveTasks` hold, which `maxConcurrentChildren` doesn't for children created together (#1389). A turn times out after 15 minutes unless `wake.turnTimeout` says otherwise, up to one hour.

#### 8.3 Bounds

`wake.maxTurnsPerHour` (default 6) and `wake.maxTurnsPerDay` (default 48) bound schedule and event wakes. Excess events coalesce into the next allowed wake. `channels.maxMessagesPerSenderPerHour` (default 30) bounds message turns per sender, so no delegate can use up the owner's messages. A message over it is refused with 429 before it is stored, so it never queues.

Turn Tasks and the Tasks a Teammate starts carry `orka.ai/teammate=<name>`, so a `TokenBudget` (proposed ADR 0079) can select them once it exists. A Teammate whose budget is exhausted stops waking, and the attention view says why.

### 9. Driving per-pull-request and per-issue work

#### 9.1 Work is started, not done, by the Teammate

A Teammate doesn't write code or publish. It starts work and follows it:

- **Monitor commands** hand a pull request or issue to the monitor's own loop, with that monitor's Agents, validation, credentials and readiness, including ADR 0082's `UntilMerged` ownership where the monitor uses it.
- **Template Tasks** run one-off work: an investigation, a read-only plan, or a change on the Teammate's own branch.

The Teammate follows its work through the journal and event wakes, not by polling.

#### 9.2 Readiness and merging are unchanged

A Teammate adds no readiness gate. Its pull requests reach merge-ready through the monitor's existing readiness (`controller/repositorymonitor_readiness.go:172`) and the repository's own rules. A person, or GitHub auto-merge that a person enabled, merges.

### 10. Reporting and questions

#### 10.1 The digest

On `digest.schedule`, the controller runs a digest turn. The digest has two parts:

- **A fixed part the controller computes from records**, with #1750's sections: done, in progress, blocked, needs you, failed or cancelled. Counts and ages come only from the records in 7.3, the same records always give the same report, an empty period says "nothing to report", and an unreadable record is named, not omitted.
- **A short narrative the agent writes**, at most 4 KiB, marked as written by the agent.

The narrative is stored as a Session message and delivered to the home channel. `GET /api/v1/teammates/:name/digest` recomputes the fixed part on read and returns it with the latest narrative, so nothing new is stored. Numbers in the digest are for people. They never feed a prompt.

#### 10.2 Questions and decisions

- **A held action** (5.3) is a decision with options: approve or decline.
- **`ask`** puts a free-form question to the owner. It is a message on the home channel, and the owner answers by messaging the Teammate from any channel.
- **Pending decisions** appear in the attention view, in `get_teammate` and in the digest's "needs you" section.

#### 10.3 Steering from outside

An external manager agent steers a Teammate entirely through existing paths and the messages route:

- **Instruct:** `send_teammate_message`, or `POST .../messages`, as the owner or as a delegate.
- **Read:** `get_teammate` for status, the digest and pending decisions; `list_teammate_messages` for replies.
- **Answer:** `decide_approval`, which ADR 0043 already serves, as the owner or through an API principal of a delegate with `Decide`. A manager agent with its own identity that instructs the Teammate can't approve held actions until the owner restores (5.3); until then they go to the owner, which is the maker-checker rule #1659 sets for held replies. A manager agent that only reads and decides, and never instructs, decides from the start. An owner who wants one agent to both instruct and decide can give it their own credential, at the cost the next paragraph describes.
- **Be told:** signed webhooks from `spec.notify.webhookURL`.

Orka can't tell a person from an agent holding that person's credential (ADR 0043, Consequences). A manager agent with its own identity, listed as a delegate, keeps the difference visible in every record.

### 11. Stopping

All stops compose deny-wins. None can be lifted by the Teammate, by its ServiceAccount, by a Task it started, or by any text.

- **`spec.suspend`** is set by the owner or an admin.
  - It cancels the running turn.
  - It starts no new turns, and the gate refuses every action.
  - Undecided held actions expire, and approved ones that haven't run don't run.
  - It cancels non-terminal Tasks the Teammate started.
  - Messages queued when it is suspended, or arriving while it is, get a controller-written reply saying so, and are not run on resume. A wake queued when it is suspended is dropped, and none is queued while it is suspended.
  - Monitor work it queued stays under the monitor's own controls (`stop`, `orka:pause`, `suspend`) and is listed in the digest. Stopping it is a separate act by a person.
  - Resume starts nothing that was cancelled.
- **Stop the line (#1749), once it lands.** `stop_the_line` is always offered to a Teammate's turns and to the Tasks it starts. The owner and delegates can also raise a concern through the API and CLI. A concern against a Teammate:
  - sets `Stopped`;
  - suspends it as above;
  - demotes every class to `Propose` (4.5).

  Only the owner's acknowledgement lifts it. It never expires into a resume.
- **Agent pause (#1161), once it lands.** A paused Agent is a stopped Teammate: Task admission refuses its turns, the gate refuses its actions, and its undecided held actions expire. Pausing a template's Agent stops the Tasks from that template, as for any Task on it.
- **Installation hold (#1671), once it lands.** An installation `WorkHold` refuses turn creation and every gate execution. Held actions can't be approved while it is engaged. After release, every check re-runs before anything executes. A Teammate-scoped hold can use #1671's scopes once they exist.

### 12. Identity, and more than one Teammate

#### 12.1 One identity across channels

`displayName` is how the Teammate appears in the CLI, the dashboard, digests and monitor command records. A chat adapter shows its own platform identity. On a forge, a Teammate acts through its monitors' and templates' credentials (3.2), so its pull requests, comments and statuses come from the installation's bot.

`spec.identity.github` may later select `Owner`, to have a personal Teammate act as its owner. It is refused until a requester-identity record admits a Teammate as a caller for its owner. ADR 0090 as proposed can't: its stamp comes only from the person's own session, and a GitHub-requester Task can't delegate or set `sessionRef` or `schedule`. When admitted, such actions are made with the owner's GitHub App user token, so GitHub shows them as the person with the App's badge. Orka's records name the Teammate as the actor and the owner as the person it acted for.

#### 12.2 Several Teammates

A namespace may hold any number of Teammates. Each has its own Agent, ServiceAccount, Session chain, channels and owner. A Teammate that shares an Agent or a ServiceAccount with another is not Ready; as for `accountableFor`, the older one keeps it (2.4). A shared Teammate for an installation and a personal Teammate owned by one person are the same kind with different owners, purviews and accountability; 2.4 keeps them from driving the same monitor.

In this record, Teammates don't instruct each other. A Teammate's ServiceAccount, its turns and the Tasks it starts can't be delegates of any Teammate, and no class sends a message to one. Managers of Teammates and #1662's hierarchy rules are a later record.

### 13. Lifecycle

- **Ready** needs all of these:
  - `--teammates-enabled` is on, and the admission policies of 2.2 and their bindings exist;
  - the Agent exists, is an ACP runtime Agent, is this Teammate's alone, and its ceiling fits 3.3;
  - the ServiceAccount exists, is this Teammate's alone, holds no write on `teammates`, and sets `automountServiceAccountToken: false`;
  - a write template exists only with `purview.commitAuthor` set;
  - every purview reference resolves, and every template Agent allows only the tools 3.2 permits;
  - every purview monitor's forge and publication credential passes 3.2's check;
  - it keeps every monitor in `accountableFor` (2.4);
  - the runtime advertises what its turns need (section 14);
  - the gateway service runs (`--gateway-enabled`, `cmd/main.go:1985-1990`), because its dispatcher claims every inbox entry (6.2).

  `ChannelsReady` reports each binding separately.
- **Create.** The controller creates the first Session lazily, at the first turn.
- **Delete.** A finalizer:
  - cancels turns and the Tasks the Teammate started;
  - expires its held actions;
  - deletes its Sessions;
  - deletes its `ExternalEffect` records once none is in flight.

  Monitor command records, the Tasks' own records and applied memory stay as the audit trail and reviewed knowledge. Deleting is how a Teammate is retired.

### 14. Flags, capabilities and readiness

- `--teammates-enabled`, off by default, turns on the controller, the gate tools and the routes. With it off, a Teammate reports `Ready=False` with reason `Disabled`, and its references are ignored.
- **Task provenance admission is required.** The controller refuses to start with `--teammates-enabled` unless Task provenance admission is installed, as it already refuses for an agent identity issuer and the workspace provider API (`cmd/main.go:150-164`) and for the AHP host (`cmd/ahp_host.go:62-66`). Without it, a Task could carry forged Teammate labels and write into a Teammate's Session.
- **Capabilities.** A turn needs a runtime that serves brokered tools and advertises an empty `providerHostedTools` list (3.3). The controller checks the runtime's advertised capabilities (`GET /v2/capabilities`), and for an external runtime its registered tool allowlist, never the runtime's name.
- **No new readiness gate** (9.2).

## Worked example: a Teammate for a shared Orka installation and its platform repository

One Teammate covers an Orka project repository and the platform repository that deploys the installation. The owner, and the owner's manager agent outside the cluster, give it work. Later, people reach it from a chat surface through an out-of-tree gateway adapter. It acts as the installation's bot, never as a person.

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
  accountableFor:
    monitors: [project, platform]       # <org>/<repo> and <org>/<platform-repo>
  purview:
    monitors: [project, platform]
    tools: [cluster-status, infra-plan-tool]   # operator-provided read-only Tools
    turnWorkspace: {monitor: project}
    taskTemplates:
      - name: read-platform
        agentRef: {name: researcher}
        repository: {monitor: platform}
        workspace: {intent: read}
      - name: infra-plan                # a plan or dry run; the Agent's cloud access is read-only
        agentRef: {name: infra-planner}
        repository: {monitor: platform}
        workspace: {intent: read}
        timeout: 30m
      - name: change
        agentRef: {name: implementer}
        repository: {monitor: project}
        workspace: {intent: write}      # teammate/installation/* branches and their pull requests
    maxActiveTasks: 3
    commitAuthor: {name: <bot name>, email: <bot email>}  # required by the write template (13)
  autonomy:
    default: Propose
    classes:
      monitor.review: ActAndReport
      monitor.fixCI: ActAndReport
      monitor.updateBranch: ActAndReport
      monitor.implement: ActAndReport
      task.read-platform: ActAndReport
      task.infra-plan: ActAndReport
      task.change: ActAndReport
  channels:
    home: {api: {}}
    delegates:
      - name: manager-agent
        principals:
          - {issuer: <issuer>, subject: <manager-agent-subject>}
        may: [Instruct, Decide]
        ceiling: ActAndReport
      - name: colleague
        principals:
          - gateway: {name: chat, accountId: <account>, contextId: <direct-conversation>, senderId: <colleague-sender-id>}
            audience: Direct            # used once the chat channel lands (slice 10)
        may: [Instruct]
        ceiling: Propose
  wake: {schedule: "0 * * * *", timeZone: UTC}
  digest: {schedule: "0 8 * * 1-5", timeZone: UTC}
  notify: {webhookURL: <manager-agent-webhook>}
```

The installation-teammate ServiceAccount's Role allows:

- `get` and `list` on tasks, monitor items, work actions and events;
- `create` on `repositorymonitors/commands`, for `project` and `platform` only, and no `patch` on any monitor;
- `create` on `tasks`, and `use` on the agents `researcher`, `infra-planner` and `implementer`.

It allows nothing else, and nothing holds a token for it (3.1). The Teammate's Agent allows read-only file tools and the Teammate tools. `researcher` allows read-only file tools. `infra-planner` allows read-only file tools and `cluster-status` plus an operator-provided plan Tool, both listed in `purview.tools`, whose cloud credential is read-only and held by the Tool. Both monitors use App installation tokens, which 3.2 checks.

What it does:

- **Without asking:** reads both repositories (its turn workspace and `read-platform`) and cluster status; queues review, fix-CI, update-branch and implement commands on both monitors; runs a read-only plan; opens and updates pull requests on its own branches; writes the digest; asks its owner.
- **Only by asking:** merges, deployment approvals, any cloud write, Secret or RBAC changes, deletes and spend. These are `propose.*` requests with no executor. The person decides and acts.
- **Who decides:** the owner decides held actions. Once the manager agent has instructed the Teammate, it decides nothing until the owner restores (5.3). A separate decider, such as a second agent that only reads and decides, listed as its own delegate with `Decide` and no `Instruct`, can decide in the meantime.
- **Who can stop it:** suspend, stop-the-line, the Agent pause and the installation hold all apply.
- **Chat:** once the gateway channel lands, a colleague reaches it from a direct conversation through a binding pinned to them, with the delegation check on every message. Their message caps every turn that carries it at `Propose`, including later scheduled turns (4.3), so what they ask for reaches the owner as a decision. A shared room is refused until the reply gate covers it (6.6).
- **What forge text can't do:** an issue that asks the Teammate to implement it runs at `Propose` unless the monitor's implement label was applied by a permitted person (4.2).

## Alternatives considered

- **A recipe, with no new kind.** It gives no action path, no levels, no owner routing and no private Session (Context). Slice 1 builds it anyway, to learn the shape.
- **Fields on `Agent`.** An Agent is a persona that many Tasks and bindings may use, and its editors aren't its owners. Authority attached to an Agent would reach every Task on it.
- **A persona on `RepositoryMonitor`.** A monitor is one repository. A Teammate spans repositories, channels and Task templates, and drives monitors rather than being one.
- **Agent hosts ([ADR 0035](0035-agent-hosts.md)).** A host is a per-person Pod that relays a client and keeps process state. A Teammate keeps no process memory between turns, as parked turns don't ([ADR 0041](0041-data-only-parked-turns.md)), and every effect it has goes through the gate.
- **The native autonomous coordinator** (`coordination.autonomous`). It is native-only, follows one goal through numbered iterations, has no channels, and gates only custom tools.
- **Levels in the prompt or the charter.** A prompt is not a control (#1664).
- **Levels through brokered tool approvals** (`approvalRequiredTools`). Only qualified AgentKit and Foundry runtimes support them, a held call keeps the runtime busy for the whole review, and they bind a tool name rather than a class and its target.
- **A ServiceAccount token in the runtime, or behind a Tool, calling write routes.** RBAC can't tell one monitor intent from another, a `Propose` hold would need a second approval system, and a token on the Tool path could reach any route RBAC allows. The gate keeps the token out entirely and uses the ServiceAccount only as a subject to check.
- **One Session per channel.** That splits the state the Teammate exists to share.
- **New store types for the inbox, the journal or the digest.** Each would bump the storage contract for every backend (#512). Sessions, execution events, monitor records and `ExternalEffect` objects already hold what is needed, and the journal and the digest's fixed part are computed on read.
- **Levels on a shared policy object.** That could fit several Teammates with one policy, but it splits one Teammate's authority across two objects with different editors. This record keeps levels on the Teammate and leaves a shared bound to #1377.
- **Acting as the owner by default.** It would put a person's identity behind actions they didn't take, and ADR 0090's rules forbid it for scheduled and Session-continuing Tasks (12.1).

## Consequences

- A person can hand a project to one Teammate and steer it from the CLI, an external manager agent and, from slice 10, a direct chat conversation. Every channel reaches the same identity, conversation and work.
- What a Teammate may do is written in one object, enforced in the controller, and capped by RBAC an administrator controls. A prompt can't widen it, and a delegate's ceiling follows their words into later turns.
- The Teammate holds no credential. Its forge effects come from monitors and templates whose credentials are checked to be the installation's App, so they are bot actions with the same validation, readiness and audit as other monitor work. Every monitor command records the Teammate that asked, and none of them carries a person's override.
- Consequential actions outside a small, reversible set are questions to a person, by construction. Nothing in this record executes a merge, a deployment, a cloud write, an RBAC or Secret change, a delete or spend.
- Working state survives a lost transcript, because the journal is rebuilt from records. Conversation older than the retained epochs survives only as handovers.
- A Teammate's conversation is private to its owner and, for their own messages, its delegates. Tasks it starts from templates are not.
- New surfaces to maintain:
  - the `Teammate` kind, its controller, its two admission policies, its roles and the `use` verb on `teammates`;
  - `teammate_read`, `teammate_act`, and the class schemas and executors;
  - approvals of kind `action`, decidable after their Task;
  - the Teammate routes, their CLI commands and three MCP tools;
  - `GatewayBinding.teammateRef`, delegate entries with `audience`, gateway Sessions under the Teammate's identity, and routing by protocol in the gateway dispatcher and in the API's resolution of a Task's owner;
  - channel and sender headers in the replayed transcript;
  - Task admission for Teammate Sessions and Agents, and AHP-style privacy for turn Tasks;
  - `purview.commitAuthor` for write templates;
  - the API's refusal of writes by a Teammate's ServiceAccount;
  - the credential check for App installation tokens;
  - the runtime capability `providerHostedTools`, behind an opt-in request header;
  - monitor command records with source `teammate`, a third source that carries no person's override (5.4).

## Impact on existing installations

- **Nothing else changes without a Teammate.** The kind is new and `--teammates-enabled` is off by default. Every rule below applies only to objects that name a Teammate, to a Teammate's Sessions and Tasks, or to its ServiceAccount, except two that apply on every installation: the end of a retry loop (Tasks on another source's Session) and the command-source rule (Monitors).
- **Task provenance admission** must be installed before `--teammates-enabled` can be turned on (14).
- **Task admission** refuses a Task naming a Teammate's Agent or Session unless the Teammate controller created it. An Agent becomes a Teammate's only when a Teammate names it, so existing Tasks on that Agent stop being admitted. The Teammate isn't Ready while non-terminal Tasks of other creators still use its Agent, and says so.
- **Tasks on another source's Session, on every installation.** A Task whose `sessionRef` reaches a Session a gateway binding owns now fails with a reason that names the owner, instead of requeueing until its deadline (7.1). Such a Task could never run, so only how it ends changes.
- **Replay headers** (7.1) apply only to Teammate Sessions. Gateway Sessions bound to an Agent replay as today.
- **The API** refuses every route except `GET` to a Teammate's ServiceAccount. No ServiceAccount is a Teammate's until a Teammate names it.
- **Approvals.** Kind `action` is new. Approvals of every existing kind keep today's rules, including the refusal of decisions on finished Tasks.
- **Gateways.** `teammateRef` is an optional field, behind `--teammate-chat-enabled`, and setting it needs `use` on the Teammate. Events through such a binding are admitted under the Teammate's identity (6.2). A binding without it behaves as today. An older controller reads a binding with `teammateRef` and no `agentRef` as invalid and creates no Task, which fails closed. The adapter protocol doesn't change.
- **Runtimes.** `providerHostedTools` is a new optional field in the capability response. Responses decode strictly, so a runtime sends it only to a controller that asks with the opt-in header (3.3), and controller and runtime images can upgrade or roll back in either order. A runtime that doesn't send it keeps serving every other Task as today; it just isn't admitted for Teammate turns or template Tasks.
- **Gateways' dispatcher** routes by `protocolVersion` before resolving a Gateway, and the API resolves a Task's owner by the same field (6.2). Gateway events keep `orka.gateway.v1` and behave as today.
- **MCP.** Three new tools replay new routes. No existing tool or permission changes (ADR 0043).
- **Monitors.** A command the gate submits is recorded with source `teammate`, a third source that counts as a person's for no override and as the monitor's own policy for no policy-only path (5.4). API, comment and label commands keep their source, author and overrides. On every installation, slice 2 makes the override predicates grant a person's override only to those three sources, so a source a release doesn't know counts as a person's for nothing; no command today carries another source.
- **Memory consolidation** is unchanged. It already skips gateway-type Sessions (7.5).
- **Storage.** No `ContractRevision` change.
  - Conversation and digest narratives are messages in gateway-type Sessions.
  - Inbox entries, chat included, are gateway event records with the Teammate in the gateway and binding identity fields, routed by protocol in the one dispatcher; API and wake deliveries are written terminal (6.2). Their one fallback is an optional family behind a storage capability.
  - Held actions are approval execution events with a new kind value.
  - Effects are `ExternalEffect` objects in Kubernetes.
  - Monitor commands carry new source and author values.
- **Upgrade order.** Apply the CRDs before the controller.
- **Rollback.** First suspend every Teammate (11), wait until no non-terminal Task carries `orka.ai/teammate=<name>` and none of its inbox entries is queued, and remove `--teammates-enabled` and `--teammate-chat-enabled` from the controller's arguments, which an older controller rejects at start-up. Suspension cancels each Teammate's running turn and the Tasks it started, answers its queued messages, expires its undecided held actions and starts no new turn, so none of its turns or Tasks is left running under a controller that doesn't know it. What an older controller still does:
  - It ignores the `Teammate` kind and has no messages route. Its gateway dispatcher would expire a Teammate entry still queued as an event for a missing Gateway, so nothing runs from one.
  - Its API sees turn Tasks as gateway Tasks whose Gateway doesn't exist and refuses to read or decide them (`api/task_access.go:190-282`), so retained turns are hidden from everyone, the owner included, until a roll-forward. It doesn't refuse writes by a Teammate's ServiceAccount (3.1), for which nothing holds a token.
  - Rolled back to a release with slice 2, its monitor controller grants source `teammate` no person's override. Rolled back further, it treats every command with source `teammate`, queued or already recorded, as a person's, so each may reset review-failure backoff or clear a repair park on its head once. Suspension doesn't prevent this, because monitor work a Teammate queued stays under the monitor's own controls (11).
  - It keeps using runtimes of this release, because it never sends the `providerHostedTools` opt-in header (3.3).

  Rolling back without the suspension is unsupported: running turns and template Tasks continue as ordinary Tasks.
- **Breaking changes:** none.

## Known limitations and open questions

These are known gaps, left for the slices or a later record:

- **Ceilings bound levels, not information** (4.3). A delegate's message still shapes what the Teammate knows and may say to the owner, and every delegate shares everything the Teammate knows (2.3). Compartments wait for #1664's memory-scope record, and a private Teammate needs its own namespace, which today means its own installation (#630).
- **Orka can't tell an owner from the owner's agent** holding the owner's credential (10.3). Until an executor exists for a pinned class (4.4), a decision on it only informs the Teammate.
- **Chat is direct-only**, on the owner's statement for each conversation, until the reply gate covers gateway replies and adapters report visibility (6.6). Orka trusts the adapter's sender ID, as it does for any gateway today; a signed sender assertion needs a new gateway protocol version. A chat home channel needs one too, to send a message that answers no event.
- **One repository per Task, one namespace per installation.** A Teammate that spans repositories reads the others through templates, each on one repository (`api/v1alpha1/task_types.go:1179-1232`), and lives in the controller's watched namespace (#630).
- **Agent-written text is replayed.** Handover notes and earlier replies are replayed to later turns, so an instruction planted in forge text that the agent repeats can recur. The journal carries IDs, not text, the handover is framed as untrusted, and 4.2's item rule keeps forge text from choosing what runs at `ActAndReport`, but the reply gate is the real control.
- **The inbox's fit in gateway event records** is decided (6.2), but its field values and the terminal delivery are only proven when slice 5 admits the first entries.
- **No transaction-token subset checks.** Teammate turns carry no transaction, so the child checks of `delegate_task` don't apply. The gate, RBAC and templates bound them instead.
- **The credential check is GitHub's** (3.2). Other forges need the equivalent check from their provider, under the proposed forge provider contract (#1723).
- **Template Tasks are namespace-visible** (6.5), so a Teammate whose prompts must stay private needs its own namespace.

Open questions for the owner of this record:

1. **Where do levels live?** On the Teammate, or on a shared policy object several Teammates use (#1662)? Recommendation: on the Teammate now, and a namespace-wide bound later through #1377.
2. **Does suspending a Teammate stop monitor work it queued?** Recommendation: no. Leave it under the monitor's controls and list it in the digest, because cancelling a repair mid-flight is itself a write a person should choose.
3. **Who may name an owner?** Recommendation: the admin role only, with `owner` immutable. Add owner consent (the named person accepts before the first wake) in a later slice.
4. **What default ceiling should a delegate get?** Recommendation: `Propose`, so a colleague's requests reach the owner as decisions unless the owner raises an API delegate's ceiling.
5. **How long should a delegate's ceiling stick?** Recommendation: until the owner restores (4.3, `status.cappedSenders`). The alternative, only the turn their message started, lets a scheduled turn act on their request at full level. The cost is that an active chat channel keeps the Teammate at `Propose` until the owner clears it.
6. **What are the default wake and message caps?** Recommendation: 6 turns an hour and 48 a day, and 30 messages an hour per sender, revisited once ADR 0079 budgets exist.
7. **What thresholds should rotation use?** Recommendation: 40 messages or 7 days, keeping 4 epochs, then measure handover quality against turn cost.
8. **Should a turn get a read-only workspace?** Recommendation: yes, optional and on one purview monitor's repository, because reading code through a Task for every question costs a Task each time.
9. **May direct chat come before the reply gate?** #1662 asks that nothing be built before #1658. Recommendation: yes for direct conversations only, behind `--teammate-chat-enabled`, on the owner's recorded statement per conversation (6.6), because the alternative leaves the Teammate reachable only from the API until #1658 also covers gateway replies. Shared rooms wait either way. This is a question for #1662's owner as much as for this record's.
10. **Should a delegate who instructs ever decide?** Recommendation: not until the owner restores (5.3), because nothing reliable ties a later request to the instruction it came from. Lineage through handovers was considered and rejected: the agent writes the handover and can paraphrase a request without naming its source.

## Slices

Each slice maps to one issue. Slice 1 runs on a kind cluster with today's primitives, and slice 2 is a fix for every installation; the rest ship behind `--teammates-enabled`. The three primitives a prototype found most missing come as early as safety allows: a Session every channel shares (slice 5), monitor commands from a turn (slices 7 and 8), and a delegation check on chat senders (slice 10). Asking comes before acting, so `Propose` (slice 7) ships before `ActAndReport` (slice 8).

1. **The recipe, on kind, with no new code.** Add an example and a guide: an Agent with a read-only ceiling; an hourly scheduled Task whose spec continues one Session (`sessionRef` with `append: true`, `concurrencyPolicy: Forbid`); read-only Tools; the owner adding Tasks to that Session; and a written report as each run's result.
   - On a kind cluster, two consecutive scheduled runs append turns to the same Session, and the second run's prompt replays the first run's result from the Session transcript (checked in the Session's messages, not in model output).
   - A message Task the owner adds to the Session appends a third turn to the same Session.
   - The guide lists what the recipe can't do (Context) and links this record.
2. **Fail a Task that reaches another source's Session, and give an unknown command source no override**, on every installation, with no flag (7.1, 5.4). It ships before any release that writes source `teammate`, so a controller rolled back by one release never reads a Teammate's command as a person's.
   - A Task whose `sessionRef` names a gateway binding's Session fails with a reason that names the owner, instead of requeueing at session preparation until its deadline.
   - A monitor command whose source is none of the API, comment, label or policy sources resets no review-failure backoff, clears no repair park and lifts no stop.
3. **The `Teammate` kind and its admission.** The CRD; admin and viewer roles and the `use` verb; both admission policies of 2.2; Ready conditions for the Agent, the ServiceAccount, purview references, the credential check of 3.2 and the `accountableFor` tie-break; the API's refusal of writes by a Teammate's ServiceAccount; the start-up check for Task provenance admission. No turns yet.
   - Creating a Teammate without `impersonate` on its ServiceAccount, or without `use` on its Agent, is refused.
   - A Teammate whose monitor's forge credential is a personal token is not Ready, with a condition that says so.
   - A request authenticated as a Teammate's ServiceAccount to any non-`GET` Orka route gets 403, and its `create` of a Task through the Kubernetes API is denied. With no Teammate in the namespace, writes by every other caller are unaffected.
   - The controller refuses to start with `--teammates-enabled` and no Task provenance admission.
4. **`providerHostedTools` in the runtime capability response** (3.3), sent only on the opt-in request header, in the built-in runtime images and the controller.
   - Each built-in runtime reports its provider-hosted tools when asked, and a runtime that sends a hosted web search lists it.
   - A controller that receives no field treats it as unknown, and a request without the header gets a response without the field, so an older controller still decodes responses from a runtime of this release.
5. **The Teammate's Session and inbox, for its owner.** Inbox entries under the Teammate's identity for the owner's API messages and for schedule wakes, routed by protocol in the gateway dispatcher, with terminal deliveries (6.2); the messages routes for the owner only; one turn per entry; replay headers (7.1); Task admission and lock checks for Teammate Sessions and Agents; turn privacy on every Task route (6.5); `teammate_read` for the journal and the conversation; the status, suspend and resume routes.
   - The owner posts a message, a turn answers it, and `GET .../messages` shows the reply. A scheduled wake then appends its turn to the same Session.
   - The replayed transcript of the third turn shows each earlier message's channel and standing.
   - A Task the Teammate controller didn't create, naming the Teammate's Session, is refused at admission.
   - With a Gateway in the namespace, the gateway dispatcher neither expires a Teammate entry nor delivers its reply to an adapter.
   - A namespace reader who isn't the owner gets 404 for a turn's result, and a caller who isn't the owner gets 403 from the messages route.
   - With no Gateway in the namespace, the owner reads a turn's result through REST and MCP, and a Task recorded on an entry with an unknown protocol gets 404.
   - `suspend: true` cancels the running turn and stops further wakes.
6. **The `orka teammate` commands and the three MCP tools** over slice 5's routes.
   - `orka teammate send` and `orka teammate messages` round-trip a message for the owner.
   - Each MCP tool makes the same SubjectAccessReviews, in the same order, as its REST route, as ADR 0043 requires.
7. **The gate, asking first.** `teammate_act` with the monitor classes at `Observe` and `Propose`, plus `ask` and `propose.*`; the narrow SubjectAccessReview of 3.1; `ExternalEffect` records; held actions as approvals of kind `action` with the stored request, decidable after their Task by the owner, with the approver's own review; exactly-once, re-checked execution; declines that demote; source `teammate` and 5.4's rule; demotion on changes to the Agent's configuration digest and the charter; `autonomy/restore`; decision wakes.
   - With the default `Propose` and a Role holding only `create` on `repositorymonitors/commands` for that monitor, a turn's `fixCI` request creates a held action that only the owner can approve.
   - Approval queues exactly one `fix_ci` command, recorded with the Teammate as its author, even across a controller restart, and the command doesn't reset the head's review-failure backoff.
   - After a decline, the same class and target in the next turn is held again, and changing the Agent's model demotes every class until the owner restores.
   - The owner decides a held action through `decide_approval` with no Gateway in the namespace, and a held action approved after its monitor came to name another repository expires instead of running.
8. **Acting and reporting on monitors.** The `ActAndReport` level for monitor classes; 4.2's item rule with the gate's own checks; 5.2's checks of monitor and item state; wakes on monitor command outcomes.
   - With `monitor.fixCI: ActAndReport`, a turn's request on a pull request in the repair scope queues the command at once, a controller-written notice of it reaches the home channel, and its outcome wakes the Teammate.
   - The same request is held instead on a pull request outside the repair scope, on a fork the monitor doesn't repair, on a monitor without `repair.enabled`, and on an issue whose implement label an actor without the required permission applied. On a stopped item or a suspended monitor it is refused.
9. **API delegates.** Delegate entries with API principals and `PUT .../delegates`, with the admin-granted `get` and `status.delegatesChangedBy`; the changed-references rule of 2.2's policy; `status.cappedSenders`, sender sets and requesters (4.3, 5.3); delegate reviews and `Decide`; delegate-filtered message reads; re-checks before a queued turn.
   - The owner adds a delegate with `PUT .../delegates` without holding `impersonate` on the ServiceAccount, and the change is recorded with the owner as its editor.
   - After a message from a delegate with ceiling `Propose`, a request in every later turn, including scheduled turns after the window has slid past that message and turns after an admin raises the class to `ActAndReport`, is held rather than acted on, until the owner restores.
   - A delegate with `Decide` who has never instructed the Teammate approves an action the Teammate raised. A delegate with `Decide` who has instructed it can't approve any action until the owner restores, even after the window has slid past their message, and even one held before they instructed and decided after a rotation.
   - A delegate's `GET .../messages` returns only their own messages and the replies to them.
   - A delegate holding `update` on the Teammate gets 403 from `autonomy/restore`, its edit renaming its own entry or raising its own ceiling is denied at admission, and the owner's restore is recorded in `status.lastRestore` and the Session.
   - After an admin renames an instructing delegate's entry, that delegate still can't approve until the owner restores. After an admin removes an instructing delegate whose ceiling is `ActAndReport`, an `ActAndReport` action still needs that delegate's API principals' SubjectAccessReviews until the owner restores.
10. **Chat, and the owner's delegation at gateway admission.** `GatewayBinding.teammateRef` behind `--teammate-chat-enabled`, with 6.3's rules; gateway delegate entries with their conversation and `audience`; events admitted under the Teammate's identity with the adapter's details in metadata; final and interim replies delivered to the originating conversation; the delegation check on every event.
    - A message from a listed chat delegate in their listed conversation lands in the same Session as the owner's API messages, and its reply returns to that conversation.
    - An event from a sender, account or conversation no delegate entry lists creates no entry and no turn, and a binding with `senderPolicy: all` or without a pinned sender and context is refused.
    - An edit to the delegate list while a chat event is queued doesn't expire the event; the delegate re-check before its turn decides it.
    - A delegate that instructs through its chat principal can't then approve through its API principal until the owner restores.
11. **Stops.** `stop_the_line` for Teammates (with #1749); concerns raised through the API and CLI; expiry of held actions on suspension, concerns and the Agent pause; the gate's checks against the Agent pause (#1161) and `WorkHold` (#1671) as each lands.
    - A concern raised in a turn cancels it, sets `Stopped`, demotes every class to `Propose` and expires undecided held actions. Nothing runs until the owner acknowledges.
12. **Task templates.** `task.<template>` classes; credentials from the template's monitor; `purview.commitAuthor`; the branch prefix; `maxActiveTasks`; demotion when a template Agent's configuration digest changes; wakes on Task completion.
    - A `task.change` Task commits as `purview.commitAuthor` with no sign-off and no signing key, and can't publish outside `teammate/<name>/`.
    - Adding a Tool to a template's Agent demotes that template's class.
    - A fourth template Task while three are active is refused.
    - A held `task.<template>` action approved after its template's Agent changed expires instead of running.
13. **Digest and attention.** The digest turn; the fixed part computed from records with #1750's sections; the narrative; `GET .../digest`; `notify.webhookURL` on turns; Teammate items in the attention view.
    - At the digest tick, the home channel receives one digest whose counts match the records.
    - An empty period produces an explicit "nothing to report".
    - A pull request body containing instructions changes nothing in the fixed part.
14. **Continuity.** Rotation and handover, the journal rendered into every turn, and retained epochs.
    - When the Session reaches the rotation threshold, the next turn runs in a new Session whose opening message carries the journal and the handover.
    - The old Session's name is never reused, and `status.cappedSenders` still caps the first turn after rotation.
15. **Later, each with its own record or issue.** Shared chat rooms, once the reply gate covers gateway replies (#1658, #1659) and adapters report visibility; a signed sender assertion from adapters, which needs a gateway protocol version; `Announce` after #1751; `ActInAggregate` with indicators from #1162; budgets per Teammate with ADR 0079; consolidation scoped to one Teammate; workspaces with more than one repository; a Teammate in a namespace of its own (#630); acting as the owner once a requester-identity record admits it (12.1); Teammates that manage Teammates, under #1662's hierarchy rules.
