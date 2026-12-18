# 92. Let monitor agents reply to and resolve review threads within an opt-in scope

Date: 2026-12-13

## Status

Proposed. This record decides the design of [#1790](https://github.com/orka-agents/orka/issues/1790): a RepositoryMonitor's review and repair agents judge which pull request review threads are settled, and act on them through two brokered tools, inside a scope the operator opts into. Slice 1 of #1790, which makes refused thread writes visible on every monitor and closes #1490, needs no record. Slices 2 and 3 wait for this one.

- **Opt-in.** Only monitors that set `spec.reviewThreads` change, apart from slice 1's warning event and condition.
- **It supersedes seven [ADR 0064](0064-code-comment-decisions-controller.md) entries** for the Tasks of opted-in monitors that were bound with the tools (section 10). On acceptance, 0064's Status line and index row record that.
- **It applies [ADR 0039](0039-agent-identities.md) and amends nothing in it.** The agent never holds the forge credential; the controller performs every GitHub write.
- **Proposed records.** It lifts the v1 no-resolution rule of the proposed ADR 0052 ([#1155](https://github.com/orka-agents/orka/pull/1155)) for opted-in monitors, and the proposed [ADR 0082](0082-owned-pull-request-loop.md)'s §2.6 should adopt these tools before it is accepted. Neither is amended, since neither is accepted.
- **It adds no readiness gate, no storage `ContractRevision` change and no runtime capability.**
- **Breaking:** `resolve_review_thread` and `reply_to_review_thread` become reserved built-in tool names, on every installation.

Symbols and paths are as of `main` at `3c5110e`. Paths without a directory are in `internal/controller/`.

## Context

### How threads are settled today

- **The reviewer can't see the conversation.** Other authors' unresolved threads reach it as `existingThreads`: root comments only, cut to 500 runes, at most 50, with no replies and no resolved threads (`fetchRepositoryMonitorReviewContextThreads`). Orka's own threads and the pull request description aren't in its input.
- **It settles Orka's findings through a checklist.** An incremental review gets a numbered list of finding IDs and must mark each `fixed` or `open` in `previousFindings` (`repositoryMonitorReviewPreviousFindingsInstruction`). A same-head review may mark none fixed. A full review carries only open security-sensitive findings (`repositoryMonitorFindingCarriesIntoFullReview`); every other open finding leaves the ledger without being marked fixed (#1683).
- **The controller resolves Orka's threads, only at the reviewed head.** After publishing, `markRepositoryMonitorFixedFindingThreads` looks up each fixed finding's comment by its marker in this monitor's publish records, adds a Fixed badge and resolves the thread, but only while the live head still equals the reviewed head (`repositoryMonitorPullRequestThreadsMarkable`). A moved head ends the attempt as a success, so it is never retried. Other failures are retried for an hour.
- **Repairs answer other authors' threads through a JSON claim.** The repair prompt asks for an `addressedThreads` object in the final response, read from the first matching JSON object anywhere in the output. The controller posts a templated reply after a verified push, and resolves only when `resolveBots` or `resolveOnFix` allows it and the live head still equals the pushed commit (`replyExternalReviewThreadsAfterRepair`). A thread declined without a push gets no reply.
- **Refused writes are silent.** A refused resolution, such as GitHub's refusal on a pull request from a fork, leaves an INFO log line and a failed mutation record (#1490).

So a thread stays open after its fix lands whenever a push lands before the controller marks it, a full review drops its finding, or the forge refuses. On #1625 and #1717, six of Orka's finding threads got the Fixed badge, and people resolved every one by hand. A branch rule that requires resolved conversations then blocks the merge until someone does.

### Judgment and boundaries

Most controller code around reviews and repairs is a safety or trust boundary: no credential in agent Pods, a read-only review checkout, pushes only through the publisher, publish gates, suppression of security-sensitive results, author-trust filters on input, budgets and readiness. The checklist, the marker-and-head bookkeeping and the templated replies aren't boundaries. They exist because the agent was never given the threads or a way to act on them, so the controller had to turn a structured claim into GitHub writes and guess the cases in between.

Orka is a general platform, and installations trust different authors. One wants Orka to tidy up after a review bot it relies on, another wants it to answer the maintainers' threads it addressed, and a third wants it to touch only its own findings. Which threads an agent may write to is the operator's decision.

## Decision

### 1. The principle

Monitor agents get goal-level instructions, the trusted conversation as context, and brokered tools, and they judge for themselves which threads are settled and what to say. Controller code keeps only the safety and trust boundaries:

- **No credential in the agent.** The forge credential stays in the controller, which performs every GitHub write.
- **Write scope.** The operator's level, the Task's own pull request, and only threads the Task was shown. A resolve also needs the thread's trusted comments unchanged since then.
- **Text safety.** The existing sanitizer, secret check, mention and embed neutralizers, and length bounds.
- **Caps** per Task and per thread.
- **The mutation ledger and audit.** Every action is a `GitHubMutationRecord` carrying the agent's reason, and every outcome is a monitor event.
- **Staged application.** Nothing reaches the forge during the agent's turn. The controller applies an action only after it accepts the review, or after the repair settles, and only while the live head is the anchor head or descends from it.
- **Readiness is unchanged.** It reads the findings ledger as before. Thread state is not a gate.

No controller rule second-guesses whether a thread is settled. Facts that bear on it, such as whether the code under a thread changed since the thread was opened, reach the agent as information (section 5), not as conditions on the action.

For Tasks bound with the tools, this retires these controller-scripted mechanisms:

- the numbered `previousFindings` checklist, for findings that have a thread, and the blanket "Do not post comments" instruction;
- `existingThreads` as root-only excerpts, and the separate open-findings listing;
- the controller's own marking of fixed findings: the marker lookup, the head-keyed mutation, live-head equality and the one-hour retry (`markRepositoryMonitorFixedFindingThreadsBestEffort` and its inventory retry);
- the repair's `addressedThreads` claim: its permissive parsing, status normalization, templated replies, exact-head resolution and the retry replay in the mutation retry pass;
- the rule that only incremental reviews may mark findings fixed, and the full review's drop of non-security open findings.

### 2. The opt-in: `spec.reviewThreads`

```yaml
reviewThreads:
  resolve: own          # none | own | bots | all
  reply: all            # same levels; defaults to resolve
  maxActionsPerTask: 30 # 1-100
```

The levels are ordered, `none < own < bots < all`, and each includes the one before:

- **`own`:** the thread's root comment is an inline comment of a review whose ID is in one of this monitor's succeeded publish records (`ReviewPublishRecord`). A marker alone never counts: it only names the finding that a proven comment carries. Other monitors' records don't count, even in the same namespace.
- **`bots`:** adds threads whose root author is in `repair.externalComments.allowedBots`.
- **`all`:** adds threads whose root author holds `repair.externalComments.requireAuthorPermission` and, when it is set, a permission in `policy.allowedRepositoryPermissions`.

Rules:

- Unset, nothing changes: every prompt, tool set, thread mutation and ledger rule is as before.
- `resolve` is required. `reply` defaults to `resolve`, and CEL rejects a `reply` below `resolve`, because resolving another author's thread posts its reason as a reply (section 4).
- `maxActionsPerTask` defaults to 30 and accepts 1 to 100.
- CEL rejects `reviewThreads` together with `repair.externalComments.resolveBots: true`, `resolveOnFix: true` or any explicit `replyOnFix`. One field decides. The legacy fields map onto levels (Impact on existing installations).
- The levels reuse the lists that already decide whose threads are trusted as input, so write scope is never wider than what the monitor reads as trusted.

The scope is an ordered opt-in rather than a fixed policy because write trust differs per installation and nests. `own` is the safe floor, but an installation that relies on a review bot would keep re-reading that bot's settled threads, and one that trusts its maintainers' write permission couldn't let Orka close a concern it fixed. An installation that lets its agent close a person's thread also lets it close a bot's and its own, so one ordered value states the whole grant.

### 3. The tools

- `resolve_review_thread(threadId, reason)`, with `reason` at most 300 runes: one line naming what settled the thread.
- `reply_to_review_thread(threadId, body)`, with `body` at most 1,500 runes.

Both are brokered built-in tools, registered beside `run_validation` (`RegisterBrokeredCoordinationTools`, `BrokeredBuiltInToolNames`) and executed in the controller through a `ToolContext.ReviewThreadActions` interface that the monitor reconciler implements, as `reply_in_conversation` reaches its `GatewayReplySender`. Their schemas carry the bounds, and `Execute` enforces them again. Neither is in `readOnlyBrokeredTools`, so the broker's external-effect ledger makes each call idempotent per operation ID.

- **Which tools a Task gets.** A Task gets each tool whose level isn't `none`. With both levels `none`, it gets neither tool and no `discussion` (section 11).
- **Review Tasks** list the tools in `spec.agentRuntime.allowedTools`, and the read-only tool preset accepts them as it accepts `run_validation` (`taskUsesReadOnlyAgentToolPreset`, `repositoryMonitorReadOnlyBrokeredTools`). Codex's read-only surface doesn't change, since brokered names don't affect it (ADR 0064, "Brokered tools do not affect codex read-only surface").
- **Repair Tasks** get the tools injected, with the Agent's native defaults materialized first, as delegated children get coordination tools (`effectiveACPAllowedTools`). Injected tools never reach the Task's spec, so the binding event records which tools a Task was granted (section 4).
- **Ceilings.** Unlike injected coordination tools, both tools count against Agent ceilings ([ADR 0048](0048-agent-runtime-ceilings.md)). A Task whose Agent ceiling doesn't allow them fails at binding with ADR 0048's reason, as a review Task with `run_validation` does today.
- **Runtimes.** The tools need only brokered-tool support, which every runtime must already advertise to serve a RuntimePool (`SupportsTools`). No runtime is admitted or refused by name.

### 4. Stage, then apply

**A call writes nothing to GitHub.** It either stages a `GitHubMutationRecord` and returns its ID, or returns a coded refusal that the agent can act on within its turn. The record has operation `agent_resolve_review_thread` or `agent_reply_review_thread`, status `staged`, the Task as actor, the anchor head, the thread ID, the agent's text and a request digest. The call checks, each step failing closed:

1. **Binding.** The Task's UID matches the caller; the monitor controls the Task; the Task carries the monitor's created-by label; and a `review_thread_tools_bound` monitor event, written when the controller created the Task, holds the Task's spec digest, the tools it was granted, its frozen scope, its cap and its anchor kind. The tool must be one it was granted, and a review Task must also list it in `spec.agentRuntime.allowedTools`. A Task that copies an owner reference has no such event. This is `run_validation`'s pattern (`RunValidationTool.validateParent`, the `validation_review_bound` event).
2. **Scope.** The thread is in the Task's frozen thread set (section 5), and its class is within the narrower of the frozen scope and the monitor's current one. The prompt is immutable, so the controller recomputes what the Task was shown, as `alreadyRaised` validation does. A repair Task can't resolve an Orka finding thread (section 6).
3. **Text.** A refusal for anything `redactRepositoryMonitorReviewText` would redact, checked on the agent's text before the sanitizer runs, since the sanitizer turns secret-shaped text into `[REDACTED]`; then `sanitizeRepositoryMonitorReviewText`, `neutralizeRepositoryMonitorMentions` and `security.NeutralizeMarkdownEmbeds`.
4. **Caps.** At most `maxActionsPerTask` actions per Task, and at most one resolve and one reply per thread. A repeated call with the same text returns the same record; a call with different text is refused.

**The controller applies staged actions.** It applies a review Task's actions after it accepts and publishes that review. A pass whose publication is deferred to a later exhaustive pass applies its actions with that publication. It applies a repair Task's actions only after its validated push ([ADR 0038](0038-repository-monitor-repair-validation.md)), or after a repair Task that succeeded with no change to push. Every other end supersedes them: a failed, cancelled or interrupted Task, ADR 0038's `repair_validation_failed` or `repair_validation_unavailable`, and a refused publication. Each action applies only when all of these hold on live reads:

- The pull request passes the live checks that gate thread marking today, except head equality: open, on the expected base, not a draft unless drafts are included, no blocked label, and in review scope (`repositoryMonitorPullRequestThreadsMarkable`).
- The live head is the anchor or descends from it (`fetchRepositoryMonitorCompare` reports `identical` or `ahead`). The anchor is the reviewed head, the commit a repair pushed, or, for a repair that succeeded with no change, the head it started from. A review's resolve can therefore apply at a later head than the one reviewed; the next review sees the resolved thread in `discussion` and can raise the concern again as a new finding.
- The thread's class, derived again from live reads and the monitor's current spec, is in scope. A permission lookup that fails defers the action to a retry. Authority to write is never taken from a cache.
- For a resolve, the thread's revision, built from its trusted comments other than Orka's own as in ADR 0064's "Thread revisions ignore the prompt budget", still equals the revision recorded with the thread in the Task's input, as `externalReviewThreads` records one today. Otherwise the resolve is refused, since resolving would hide a comment added or edited after the Task's input was built and drop the thread from repair intake; the next Task sees the new comment.
- For a resolve, this monitor hasn't resolved the thread before, through these operations or the legacy ones, and seen it reopened since. A reopened thread is never resolved again; replies to it still apply.
- Neither the pull request's latest accepted review nor its open findings are security-sensitive, unless the monitor posts security-sensitive reviews.

**What applying does:**

- **Resolve, on an Orka finding thread:** the root comment gets the existing Fixed badge, with the head and the reason, and the thread is resolved. If someone else has already resolved it, there is no forge write.
- **Resolve, on any other thread:** the reason is posted as a reply, then the thread is resolved.
- **Reply:** the body is posted as a reply.
- Every reply is recorded as Orka-owned (`owned_external_review_reply`), so thread intake ignores it and it never counts as feedback or starts a repair. A repair's applied actions also acknowledge the thread's revision, as today (ADR 0064, "Handled threads are acknowledged by revision").
- **A retry never repeats a forge write that landed.** A resolve is two writes, the badge or the reason reply and then the resolution, and each is skipped once done, as today's thread writes are. A reply or reason carries a hidden marker naming its action record, and a retry first adopts an Orka-authored reply with that marker (`findOwnedReviewThreadReply`) instead of posting again. The badge is skipped when the root already carries it (`markRepositoryMonitorFindingAddressed`). The resolution is recorded as attempted before its forge call and its result after. A retry that finds the thread resolved skips it, and one that finds an attempt with no recorded result and the thread unresolved can't tell a lost call from a reopen, so it counts the thread as reopened and refuses (`refused:reopened`). A record is `succeeded` only when all of its writes are.

Each outcome updates the record to `succeeded`, `failed`, `refused:<reason>` or `superseded` and emits a monitor event. Failed actions retry in the mutation retry pass within its 24-hour horizon. A forge refusal also sets the monitor's `ReviewThreadsWritable` condition to False and emits a warning event that names the pull request and the forge's error. A review that is rejected or stale supersedes its staged actions, as does a security-sensitive one unless the monitor posts security-sensitive reviews, and as does every repair end listed above other than a validated push or a success with no change.

### 5. The conversation as context

A Task bound with a tool acts only on threads it was shown, its frozen thread set.

**Review Tasks.** An untrusted `discussion` block replaces `existingThreads` and the open-findings listing, and is the review Task's thread set. It takes the listing's place in the prompt prefix and is capped at 96 KiB, so the prefix reserve (`repositoryMonitorReviewPrefixReserveBytes`, 66 KiB) grows by 32 KiB and the diff context, which no longer carries `existingThreads`, shrinks to match. It holds:

- the pull request description, sanitized and cut to 4 KiB;
- Orka's open findings, each with its ID and, when it has one, its thread, within the 64 KiB bound the open-findings listing has today;
- the trusted threads: Orka's own, found from publish records, and those of allowed bots and permitted people. Each carries its trusted replies (ADR 0064, "External threads are trust-gated per comment"), newest kept; its resolved and outdated state; its path and lines; `changedSinceOpened`, which says whether the thread's file changed between the commit it was opened on and this head, or `unknown`; its revision; `mayReply`, from the scope; and `mayResolve`, from the scope, the repair rule and the reopen rule. An Orka finding thread also carries its finding's ID and ledger status.

Open findings past the listing's 64 KiB bound are left out of `discussion`, as today, and stay open (ADR 0064, "Only findings shown to the reviewer can be marked fixed"). Trimming to the 96 KiB cap drops the oldest replies first, then resolved threads, then cuts each remaining thread's root to 500 runes as `existingThreads` does, then drops the oldest unresolved threads. It never drops an open finding that `discussion` holds, or that finding's thread. A dropped thread is outside the frozen thread set, so the Task can't act on it. This is the input half of #1680.

A finding's `alreadyRaised` may name only an unresolved thread in the frozen `discussion` that Orka didn't open, validated as today (`repositoryMonitorValidateAlreadyRaisedFindings`). A new finding therefore never links to a resolved thread or to one of Orka's own and loses its inline comment.

**Repair Tasks.** Thread intake leaves Orka's finding threads out of `externalReviewThreads`, and that stays. A repair Task bound with a tool keeps `externalReviewThreads`, with `changedSinceOpened`, `mayResolve` and `mayReply` added to each thread, and gets beside it the threads of Orka's open findings, found from publish records, each with its finding ID, trusted replies, state, `changedSinceOpened` and `mayReply`. Their `mayResolve` is always false (section 6). Together they are the repair Task's thread set.

### 6. Reviews settle findings; repairs answer

A repair Task may reply on Orka's finding threads but never resolve them. Review Tasks settle findings.

The repairer wrote the change, so letting it mark its own work fixed would be self-grading. It would also close a thread whose finding the ledger still holds open, since only an accepted review changes the ledger, and readiness reads the ledger (ADR 0064, "Only accepted reviews mark findings fixed on GitHub"). The repairer's reply tells the author and the next reviewer what it changed or why it changed nothing, and the next review, at a head that includes the change, decides.

Other authors' threads carry no Orka ledger entry, so a repair Task may resolve them within the level, applied after its validated push or after it succeeds with no change.

### 7. The ledger follows the actions

- **Thread actions.** A staged resolve on an Orka finding thread marks that finding fixed at the reviewed head when the review is ingested. The thread maps to its finding through the frozen discussion, built from publish records. The reviewer still can't set ledger fields directly (ADR 0064, "Reviewers cannot set Orka's ledger fields").
- **`previousFindings` stays** for findings without a thread (outside the diff, past `maxComments`, below `minPriority`, or security-sensitive and unpublished), and for every finding when the Task has no resolve tool.
- **Every review mode may settle findings**: incremental, full and same-head. A full review's plan carries every open finding, not only the security-sensitive ones. The one exception: a same-head review can't mark a security-sensitive finding fixed, so a security verdict isn't re-rolled on unchanged code.
- **Already resolved.** A resolve on an Orka finding thread that a person already resolved settles the finding with no forge write.
- **The ledger records the review's judgment, not the forge's state.** If an apply is refused later, for example because the head was rewritten, the finding stays fixed in the ledger and its thread stays open. The next review sees an unresolved thread whose finding is fixed, and may raise it again.
- **Unchanged:** the repeat rule and the changed-lines rule.

### 8. Prompts state the goal

The review prompt replaces "Do not post comments, push commits, merge, close, label, or otherwise mutate GitHub" and the numbered `previousFindings` steps with, in substance:

> Besides reviewing the change, keep this pull request's review conversation current. `discussion` holds the description and the review threads with their replies, state, whether the code under each changed since it was opened, and what you may do in each. When this head settles a thread's concern, whichever commit settled it, resolve it with a one-line reason naming what settled it. Reply when it helps the author, for example to say once whether you agree with an answer to one of your findings. Leave a thread open when you aren't sure. Orka applies these after it accepts your review; make no other change to GitHub.

The repair prompt replaces the `addressedThreads` sentence with, in substance:

> Verify each thread in externalReviewThreads against the code rather than following it. Reply to say what you changed or why no change is needed, and resolve a thread your change settles. On the threads of Orka's own findings, only reply; the next review settles them. Orka applies these after it pushes your change, or after you finish without one.

The review result keeps its JSON for new findings, the verdict, security and tests. Its schema describes `previousFindings` as the place for findings without a thread, not as steps to follow.

### 9. Where the forge refuses, and refusals that show

Resolution needs no forge permission beyond today's. A GitHub App installation token with `pull_requests: write` and `contents: read` resolves review threads on pull requests whose head branch is in the monitored repository. On a pull request from a fork where the App isn't installed, GitHub refuses `resolveReviewThread` with "Resource not accessible by integration" (#1490), while replies still post. No permission on the App's token changes that, so it is a limitation to surface, not a setting to grant. The `forgeCredentialRef` documentation states it. There is no reconcile-time check, since the forge offers no side-effect-free one.

On every monitor, on today's paths as well as the new one, a refused thread write emits a warning event and sets `ReviewThreadsWritable` to False (slice 1). It is a condition on the monitor, not a readiness gate. Replies still post where only resolution is refused.

### 10. What this supersedes, and what it relies on

These ADR 0064 entries are superseded for the Tasks of monitors that set `spec.reviewThreads` and that were bound with a tool. They stay in force for every other Task.

| ADR 0064 entry | Becomes |
| --- | --- |
| "Thread marking re-checks the live pull request like publishing" | Superseded: the same live checks apply, but the head may be the anchor or a descendant (4). |
| "Addressed-finding mutations are keyed by head" | Superseded: actions are keyed by Task and thread. Its intent, never resolving again a thread a maintainer reopened, becomes the reopen rule, which holds across heads (4). |
| "Same-head reviews can add but never fix findings" | Superseded: a same-head review may settle findings, except security-sensitive ones (7). |
| "Findings ledger merge rules" | Superseded in part: every mode may mark shown open findings fixed, and a full review carries every open finding (7). Its repeat and changed-lines rules stay. |
| "No replies without structured confirmation" | Superseded: replies come from the agent's tool calls, staged and applied by the controller. Without a call nothing is staged, so nothing is posted (4). |
| "Threads resolve only on the pushed head" | Superseded: a repair's actions apply on the pushed commit or a descendant (4). |
| "Unknown thread statuses fall back to human" | Superseded: there are no statuses to interpret. An action is a typed call, and an invalid one is refused (3, 4). |

Kept, and relied on: ADR 0064's "Fixed-finding thread marking is limited to Orka's own reviews", whose publish-record rule defines `own`; "Only accepted reviews mark findings fixed on GitHub"; "Thread-marking failures never block review ingestion"; "Only findings shown to the reviewer can be marked fixed"; "Reviewers cannot set Orka's ledger fields"; "External threads are trust-gated per comment"; "Handled threads are acknowledged by revision"; "Security-sensitive findings are never named in published reviews"; "Built-ins shadow same-named Tool CRs"; "Forwarding Tool names exclude runtime built-ins"; "Brokered tools do not affect codex read-only surface"; and "Materialize native grant before injecting tools".

Other records:

- **ADR 0039** is applied, not amended. The token is resolved only in the controller, at apply time, and never reaches the tool result, the Task, the prompt or logs.
- **ADR 0048:** both tools count against ceilings.
- **ADR 0038** is unchanged. A repair's actions apply only after its validated push.
- **The proposed ADR 0052** (#1155) defers resolution, because Orka can't verify that a person's concern is settled, and because resolution needs an idempotent mutation ledger, head and validation checks, and a policy for who may close what. For opted-in monitors this record supplies the ledger, head ancestry, ADR 0038 for repairs, and the operator's level as that policy. Resolving a person's thread needs `all`, and a person who reopens one keeps it open. 0052's evidence and authority rules are unchanged.
- **The proposed ADR 0082** should adopt these tools before it is accepted: §2.6's controller replies and resolutions, and the thread answers of §2.4, become staged tool actions. Its §1.6 rule, that only a fix the reviewer verifies or a person's dismissal closes a finding, is section 6 here.
- **[ADR 0033](0033-user-connectors.md)'s connector tools** are not used. They act as a person's linked account behind approvals; these tools act for the monitor with its forge credential.
- **The proposed ADR 0078** (#1532) may later move `discussion` into files. Nothing here depends on it.

### 11. Tasks not bound with the tools

Binding is per Task, recorded by the binding event rather than read from the monitor's current spec, so changing the spec while Tasks are in flight never gives a Task a tool it wasn't bound with. A Task without a binding event gets neither tool, and the binding check (section 4) refuses any call it makes: one created before the opt-in or the upgrade, or one on a monitor whose levels are both `none`. It keeps today's prompt and controller paths. Those read the monitor's spec when they write, not when the Task was created, and a Task an older controller created has no record of its creation-time switches to freeze. Its legacy switches therefore come from the current levels: Orka's finding threads are marked when `resolve` is at least `own`; a thread gets a reply when `reply` covers its class; allowed bots' threads are resolved when `resolve` is at least `bots`; and people's threads are resolved when `resolve` is `all`. With both levels `none`, Orka writes nothing to review threads. Narrowing the levels takes effect on such a Task at once. Widening them acts as changing a legacy field does today, and the other authors' threads it reaches are only those already in the Task's input, which the same trust lists filtered.

## Alternatives considered

- **A raw forge token in the agent**, so that it calls GitHub itself. ADR 0039 keeps tokens out of the ACP process tree, because an agent reading untrusted pull request text can be steered into sending a bearer token elsewhere, and the token can do anything the credential can, including pushing and merging. The controller couldn't check scope, caps or review acceptance per call, or keep the ledger.
- **Controller resolution driven by structured agent output**, extending `previousFindings` and `addressedThreads` to every thread. That is today's model, and its bookkeeping is what drops cases. Each new case needs a new field and a new controller rule. The claim is read once, after the turn, so the agent can't correct a refused one, and repair claims are parsed from the first matching JSON object anywhere in the output. A tool call is validated when it is made, returns a coded refusal the agent can act on in the same turn, is recorded with its reason, and is one surface any caller can use, including the proposed ADR 0082's loop.
- **A fixed `own`-only policy.** It is the simplest and the safest floor, but Orka is a general platform and installations trust different authors (section 2). A fixed policy would either leave settled bot and maintainer threads to people everywhere or reach too far for installations that want only their own findings touched.
- **Per-level booleans**, such as `resolveOwn`, `resolveBots` and `resolvePeople`. Write trust nests, and booleans allow combinations with no coherent meaning, such as people's threads but not Orka's own. Today's `resolveOnFix` without `resolveBots` is one already. Each new class would add a field. An ordered enum states the nesting once and validates as one value.
- **Apply each call at once.** The agent would see the forge's answer, but a review can still be rejected, found stale, downgraded or found security-sensitive after its turn, and only accepted reviews may mark findings fixed on GitHub. Review Tasks would also write to GitHub mid-turn while the head moves.
- **Keep the legacy fields as off switches over the levels**, as #1740 proposed. That gives two sources of truth: `resolve: all` with `resolveOnFix: false` has no clear meaning.
- **Let the repairer resolve Orka's findings.** That is self-grading (section 6).
- **Require a code change before a person's thread is resolved**, as #1740 proposed. It is a proxy for judgment that is wrong both ways. A concern can be settled by a change in another file, or by an answer that shows it doesn't hold. An unrelated edit to the same file would satisfy it. The fact reaches the agent as `changedSinceOpened` instead.
- **Namespaced names**, such as `monitor_resolve_review_thread`, to avoid reserving plain ones. That narrows the collision without removing it, and it ties a general forge action to one caller.
- **The GitHub connector built-ins** of ADR 0033. They act as a person's linked account behind approvals, monitor Tasks have no requester, and those tools write at once.

## Consequences

- Except on pull requests from forks (section 9), a thread the reviewer judges settled is resolved even after a later push, and on full and same-head reviews as well.
- Reviewers and repairers read the conversation: the description, replies and resolved threads.
- A refused resolution shows as a warning event and a condition, on every monitor.
- Thread writes follow the agent's judgment within the operator's level. A wrong resolution is undone by reopening the thread, after which Orka never resolves it again, and every action keeps its reason in the ledger.
- A same-head review can now settle a finding that isn't security-sensitive, so requesting another review of an unchanged head can change which findings block. A trivial push can already do that today.
- Review prompts carry `discussion`, up to 96 KiB, in place of `existingThreads` and the 64 KiB open-findings listing. The prefix reserve grows by 32 KiB, so the diff context gets up to 32 KiB less room within the unchanged 700 KiB review context.
- Each apply costs a compare, and permission lookups for people's threads. `changedSinceOpened` costs a compare per original commit, cached per commit and reported as `unknown` past a small cap. The thread query also fetches each thread's original commit.
- Each role has two paths, bound and unbound, until a later record makes the tools the default, with its own impact section.
- New surfaces to maintain: `spec.reviewThreads` and its CEL rules; the two tools and `ToolContext.ReviewThreadActions`; the binding event; staged mutation records and their outcomes; the `discussion` block; and the `ReviewThreadsWritable` condition and its warning event.

## Impact on existing installations

- **Without `spec.reviewThreads`,** prompts, tools, thread mutations and ledger rules are unchanged. The one change on every monitor is slice 1's warning event and `ReviewThreadsWritable` condition when a thread write is refused.
- **To opt in:**
  - clear `repair.externalComments.resolveBots`, `resolveOnFix` and `replyOnFix`;
  - allow both tools in the ceilings of the review and repair Agents, where they have ceilings;
  - make sure no Tool has either name (Breaking, below).
- **The closest levels to today's fields** are below. The scope matches; what happens inside it is now the agent's judgment.

  | Today's `repair.externalComments` | `spec.reviewThreads` |
  | --- | --- |
  | `enabled: false` | `resolve: own` |
  | `enabled: true`, otherwise defaults (`replyOnFix` unset counts as true) | `resolve: own`, `reply: all` |
  | `resolveBots: true` | `resolve: bots`, `reply: all` |
  | `resolveOnFix: true` | `resolve: all`, which also resolves allowed bots' threads, as `resolveOnFix` alone didn't |
  | `replyOnFix: false` | `reply` left at its default, equal to `resolve` |

  `reply` defaults to `resolve`. A monitor with external comments enabled that sets only `resolve: own` therefore stops replying on bots' and people's threads; `reply: all` keeps those replies.
- **Breaking: reserved tool names.** On every installation, opted in or not, the Tool CRD's forwarding-name rule rejects a new forwarding Tool named `resolve_review_thread` or `reply_to_review_thread`, and an existing Tool of either name is shadowed by the built-in and never exposed (ADR 0064, "Built-ins shadow same-named Tool CRs"). Rename such a Tool before upgrading.
- **Readiness:** unchanged, with no new gate.
- **Storage:** no `ContractRevision` change. The new operations and statuses are values in `GitHubMutationRecord`'s free-text columns, and the binding and outcomes are monitor events.
- **Runtimes:** no new capability.
- **Upgrade order:** apply the RepositoryMonitor and Tool CRDs before the controller.
- **Rollback:** an older controller ignores `spec.reviewThreads` and runs today's defaults for the cleared legacy fields. Its mutation retry pass reads only the operations it knows, so staged actions are never applied. Tasks created with the tools may fail or run without them, since the older controller neither serves the tools nor accepts them in a read-only review's tool set. Tasks it creates afterwards follow today's paths.

## Known limitations and decided questions

- **The agent learns of a failed or refused apply** only from the next review's `discussion`, where the thread is still open.
- **The repairer's public text** relies on the reviewer's security classification, because repair results carry no security flag of their own. Applying is held while the pull request's review or open findings are security-sensitive, on monitors that don't post security-sensitive reviews, but a repair on a head with neither could still describe a weakness, as today's templated notes can. The proposed ADR 0082 records the same gap.
- **Steering by trusted text.** A trusted author's comment can steer the agent's actions within the level. Scope, caps, the reopen rule and the ledger bound it, and a person can reopen any thread.
- **Pull requests from forks.** GitHub refuses thread resolution there when the App isn't installed on the fork (section 9). A resolve is refused and shows as a warning event, replies still post, and a person resolves the thread.

Decided questions:

1. **A same-head review can't mark a security-sensitive finding fixed.** Section 7's exception stays, although #1790 reads "every review mode may settle findings".
2. **A `reply` level below `resolve` is rejected.** Resolving another author's thread always posts its reason as a reply (section 2), rather than recording it only in Orka's ledger.

## Slices

- [ ] Slice 1, every monitor: on today's paths, a refused thread write emits a warning event and sets `ReviewThreadsWritable`, and the `forgeCredentialRef` documentation states that GitHub refuses resolution on pull requests from forks. Closes #1490.
- [ ] Slice 2, review Tasks: `spec.reviewThreads` and its CEL rules, `discussion` with the larger prefix reserve and the `alreadyRaised` rule, both tools, the binding, staging and apply, the ledger and plan changes, the review prompt and the reserved names. After this record is accepted.
- [ ] Slice 3, repair Tasks: injecting the tools and recording them in the binding event, Orka's finding threads in the repair input, applying after a validated push or a success with no change, retiring `addressedThreads` and its retry replay for bound Tasks, and the repair prompt. After slice 2.
