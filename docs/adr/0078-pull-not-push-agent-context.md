# 78. Pull, not push: agent context for repository monitor Tasks

Date: 2026-12-06

## Status

Proposed. This record covers the prompts that the RepositoryMonitor controller writes for its review, repair, issue plan and issue implementation Tasks. It sets the layout and delivery of the context those Tasks read on demand, and how that layout composes with per-role Sessions (#1546).

- The default stays the full prompt used today until an evaluation shows the index keeps review quality.
- The first implementation covers the `spec.context` field, the context delivery path, the review prompt and the context-window part of the meter (section 4). The repair and issue prompts follow only if the standing evaluation shows that `index` mode holds.
- The first slice adds no new untrusted input: the pull request discussion (#1505) and the decision lines (#1546) join the bundle only with those issues' own slices, under the rules below. It also already refuses any `index` envelope whose schema and role it doesn't handle end to end, so the later write-role slices have a safe one-release rollback (Impact section).
- In `index` mode only, it partly supersedes two [ADR 0064](0064-code-comment-decisions-controller.md) decisions: "A repair Task's prompt freezes its CI input", whose frozen input moves to the context record (section 2), and "Review context budget stays far below the etcd object limit", whose 700 KiB budget and 100-file patch limit no longer bound what the bundle carries, though they still bound what can pass (section 7). It also partly supersedes two [ADR 0066](0066-code-comment-decisions-acp-runtime.md) entries, "OpenCode allows only projected skill folders outside the workspace" and "OpenCode external_directory allows only projected skill folders": a capable runtime also allows the session's context directory (section 2). The concern behind them, an agent moving or editing files outside the workspace, doesn't arise there, because the directory is supervisor-owned and never writable by the child. Section 7 says how 0064's other review-context decisions read in `index` mode. On acceptance, 0064's Status and the index table record the partial supersession.
- Per-role memory (#1546) and the order of repair work, including syncing with the base last (#1545), are separate decisions. This record states only how its context layout fits them.

## Context

Every monitor Task gets its whole context in `spec.prompt`:

- **Review** (`buildRepositoryMonitorReviewPrompt` in `internal/controller/repositorymonitor_inventory.go`):
  - the `orka.prReview.input.v1` payload;
  - the full `orka.prReview.context.v1` diff context, up to `repositoryMonitorReviewContextMaxBytes` (700 KiB);
  - in incremental mode, a follow-up block with a delta of up to `repositoryMonitorReviewDeltaMaxBytes` (192 KiB);
  - the output schema.
- **Repair** (`buildRepositoryMonitorRepairPromptWithCI` in `repositorymonitor_repair.go`): open findings, external review threads and failing-check evidence, all inline.
- **Issue plan and implementation** (`buildRepositoryMonitorIssueActionPrompt` in `repositorymonitor_issue_actions.go`): the issue body and every prior action, inline.

Every monitor Task runs on a built-in ACP runtime, because the controller refuses other reviewer and implementer Agents (`repositorymonitor_controller.go`). The ACP runtimes resend the whole conversation on every model call. A full review of a medium pull request measured about 37k tokens of prompt, about 36k of it diff context, and that prompt is paid again on each call the reviewer makes in the Task.

The reviewer can already pull context. Its workspace is a read-only checkout of the head. `readOnlyAgentAllowedTools` in `internal/controller/job_builder.go` lists `Read`, `Glob`, `Grep` and `LS` on `/workspace/**`, and the effective preset (`effectiveACPAllowedTools` in `acp_runtime_profile.go`) is `Glob`, `Grep` and `Read` on Claude and Codex, and `Read` and `Glob` on OpenCode, plus any brokered tools. Those are the runtimes the monitor accepts for a reviewer. The checkout has no Git metadata, so the agent can't produce the diff itself. That's the one part of the context it can't fetch for itself.

Repair works in steps that forget each other (#1546). The review Task has no Session, and the repair Task's per-branch Session has `append: false` (`createRepositoryMonitorRepairTaskWithEvidence`), so no Task sees an earlier one's work. #1546 proposes one Session per role per pull request, continued with `sessionRef.append: true`, where each prompt carries only what changed since that role's last turn plus a short list of the decisions the monitor already stores. A Session's history is resent on every model call, so what each turn adds to it matters as much as what the first turn sends. For gateways, Orka Sessions keep the user-visible history, each turn's prompt and result, while runtime-native transcripts are execution projections that can be discarded or replaced ([ADR 0020](0020-gateway-session-canonical-history.md)); #1546 applies the same model to monitor Sessions.

Two external results point the same way:
- **Freehand (arXiv 2612.02442):** a minimal harness (a shell, its own memory and a meter) beat first-party harnesses at about half the cost. The result reverses for weaker models.
- **HarnessTax (arXiv 2612.05657):** the harness barely moves task success but moves cost by 1.3–5×. Tool definitions are a prefix cost on every call, and capping tool output cut cost by about 14%.

Open issues ask for parts of this already:
- #1503 asks incremental re-reviews to send only the delta plus a file index. Its comment extends that to full reviews, with patches as workspace files.
- #1505's second comment replaces a dump of the pull request discussion with a one-line index plus files.
- #1500 asks for a stable prompt prefix, so repeat Tasks on a head reuse the provider's prompt cache.
- #1507 merges findings, threads and failing checks into one repair, which makes the repair prompt larger.

The design principle: give an agent a short brief and an index, and a way to pull detail when it needs it, rather than the whole book in its prompt.

## Decision

### 1. What stays in the prompt

Every monitor prompt in `index` mode carries:

1. **The task:** what to do and for which head or issue snapshot.
2. **The output contract:** the result schema and the fields that must be echoed exactly (`repo`, `prNumber`, `headSHA`, `snapshotDigest`).
3. **The constraints:** read-only rules, the validation instructions, untrusted-data framing, and the rule that truncated or missing context never justifies `passed` or `skipped`.
4. **An index:** one line per item, with the path of the file that holds its detail:
   - **Changed files:** status, added and removed lines, `patchFile`.
   - **Delta:** in incremental mode, the changed-file entries the delta touches, each with its `deltaFile` and `changedSince: <sha>`. When the main context was truncated, the delta is the unfiltered compare and can include files outside the changed-file index; those get positions after the last index entry.
   - **Decisions**, for the reviewer: the open findings from the ledger (ID, priority, `path:line`, status and title) within today's `repositoryMonitorOpenFindingsMaxBytes` cap, thread answers and repair outcomes (section 3). Write roles get no decision entries in this record; whether the repairer carries a decision list is #1546's decision.
   - **Threads, reviews and comments**, for the reviewer only: ID, author, head SHA for reviews, `path:line`, resolution state and the first 80 characters, cut after sanitizing. Like every untrusted value in the prompt, these appear only JSON-escaped inside controller-framed envelopes, so no comment can plant an envelope marker line. Write roles (repairer and implementer) get only the inputs they get today, filtered the same way: the repairer's external review threads pass `repair.externalComments` (`allowedBots` and `requireAuthorPermission`), and the whole pull request discussion is never in a write role's bundle.
   - **Failing checks:** name, conclusion and `evidenceFile`.
   - **For issue Tasks:** the issue snapshot and each prior action, with its file.

The index uses new envelope schemas with their own begin and end markers (for review, `orka.prReview.contextIndex.v1`), carrying the same fields as today's envelopes. The controller's parse-back learns to read both: `repositoryMonitorReviewPromptContext`, `repositoryMonitorReviewPromptDelta`, `repositoryMonitorReviewChangedLines`, `repositoryMonitorReviewSawEveryChange` (which also needs the materialized-digest report), `repositoryMonitorExternalThreadsFromPrompt`, `repositoryMonitorRepairCIInputFromPrompt`, `repositoryMonitorRepairPromptInstructionsMatch` and `repositoryMonitorReviewPromptMatchesExpected`. An `index` prompt with no matching record is never treated as one that predates CI evidence (`repositoryMonitorRepairPromptPredatesCIEvidence`). The dispatcher reads the `contextDigest` declaration only from the trailing digest envelope (below), never from free prompt text, so text quoted from a pull request can't trigger a hold. A controller that predates `index` mode finds no envelope it knows in an `index` prompt, so its verdict gate returns "the review task carried no embedded diff context" and a `passed` verdict can't pass. The bulky fields leave the envelope:
- a moved patch is marked `"patchOmitted": "file"` with its `patchFile`;
- moved thread bodies and evidence text become `bodyFile` and `evidenceFile`.

The trailing per-run block, not the leading envelope, carries `contextDigest` in its own controller-framed JSON envelope with fixed markers at the end of the prompt. The dispatcher and the parse-back read it only from that position, so index text can never forge it. It is the SHA-256 of the bundle's manifest (section 2), since the manifest covers discussion and CI state. Comparing prompts therefore still binds the content the agent reads. Where parse-back today reads frozen input from the prompt, such as a repair Task's CI input, it reads the controller's context record (section 2), which keeps everything ingestion needs after the bundle itself is retired.

**Prompt layout, stable part first** (#1500). Only content that is fixed for a base and head goes in the leading part:
1. static instructions;
2. the output schema, the same in every review mode (follow-up fields such as `previousFindings` are described, not omitted), with per-head values described, not filled in;
3. the changed-file index for `base...head`, in compare order and numbered by that order.

The leading file index has a fixed reserved share of the prompt budget, and the trailing block is trimmed only within its own share (section 7), so the size of the per-run block never moves the leading bytes. Everything that can change without a new head goes in a trailing per-run block: the delta entries and `changedSince`, the decisions, the discussion, failing checks, prior issue actions, `contextDigest`, and the values the result must echo. A retry, a same-head re-review or an exhaustive pass on the same base and head therefore sends the same leading bytes, while findings, threads and CI state move freely behind them.

### 2. Files outside the checkout, not new tools

Detail moves into read-only files in a per-session context directory that the supervisor owns, outside the workspace checkout. Paths below are relative to it:

```
index.json                      # the manifest: the prompt index, with every other file's path, size and SHA-256
meter.json                      # written by the supervisor at runtime, not part of the bundle (section 4)
review/patches/<n>.patch        # one changed file's patch; <n> is its index position
review/delta/<n>.patch          # incremental delta, same numbering
review/discussion/<n>.md        # reviews, threads and comments (#1505); <n> is its index position
repair/threads/<n>.md           # external review threads in the repair input
repair/checks/<n>.log           # sanitized failing-check evidence
repair/outcomes/<n>.md          # earlier repair outcomes for this pull request (section 3)
issue/snapshot.md               # issue body at snapshotDigest, and its comments (bound by contextDigest)
issue/actions/<n>.md            # prior triage, research, plan and implementation outputs
```

- **Numbered paths.** Paths use the index position never a repository path or a GitHub-supplied name or ID. An attacker-controlled file name can't steer a path. The index names every file's exact path, so the agent never depends on `Grep`, which OpenCode's preset lacks.
- **Bounds.** Listed findings keep their bodies in the prompt, within today's 64 KiB open-findings listing, so what "shown" means for a finding is unchanged and there are no finding files. Every category of file (discussion, threads, checks, outcomes and prior actions) is capped in number, newest kept, and the index says how many of each were dropped. If the manifest would still exceed its bound, the Task is created in `full` mode instead. Each file other than `index.json` is capped at 256 KiB; the manifest has its own bound, sized for the file-entry cap, and is never truncated. A larger item is cut at a line boundary, marked truncated, and its index entry says so. A cut patch is an incomplete patch: it sets the envelope's `Truncated.Files` (or the delta's, for a delta patch) exactly as an omitted patch does today, with the same exemption for a wholly added file whose content is in the checkout. A patch file counts as complete only if its added and removed lines match GitHub's counts. The bundle is capped at 16 MiB, and patches are packed before discussion, evidence and prior actions, so a flood of comments can't push patches out. Because the bundle is no longer bounded by prompt size, it can carry the patch of every changed file the compare listing returns, rather than the 700 KiB the prompt allows today; the compare listing's own limits and patches GitHub omits still fail closed under today's truncation rules. Above 16 MiB the index marks the remainder as omitted, and today's truncation rules apply (a truncated file list can't give `passed`).
- **No new tool for reading.** Every built-in runtime has `Read`, the agents already know it, and a new tool definition would add prefix cost to every call. Reading files is the pull mechanism.

**Why outside the checkout.** A directory inside the checkout would collide with a repository's own files, would need an exclusion from every workspace delta and every ownership walk the supervisor runs over the session tree, would sit in a directory the child owns on write Tasks, and would persist into the next Task of a session-reused workspace and into durable checkpoints. Outside the checkout none of that arises: the workspace delta (`workspacedelta.BuildWithLimitsContext`), the ownership walks (`acp.ReclaimSessionOwnership`, `acp.FinalizeSessionOwnership`, `ProtectReadOnlySessionWorkspace`), durable workspaces and the publisher's path rules (`validateWorkspacePath` in `internal/publisher/artifact.go`) are all unchanged, and a repository's own `.orka/` or any other path is just repository content.

**Delivery.** A content-addressed context artifact, owned by its Task:

- **A deterministic manifest.** `index.json` is the manifest: it lists every other file's path, size and SHA-256, and `contextDigest` is the SHA-256 of `index.json`. The prompt carries `contextDigest`; no file in the bundle carries it. The tar archive is canonical (entries sorted by path, fixed modification time, owner and modes), but only `contextDigest` has to be stable; the archive digest is recorded once and never recomputed, since archive bytes can differ across library versions.
- **Frozen before the Task exists.** The bundle's inputs include discussion, threads and CI evidence, which change between reconciles, so the monitor never rebuilds a bundle to compare it. Before it creates the Task, it writes a context record in its store, keyed by namespace, the Task's deterministic name and `contextDigest`, holding the manifest, `contextDigest`, the archive digest and size, the listed findings and, for repair, the failing checks the prompt listed. Adopting an existing `index` Task requires the record to be already bound to that Task's UID, and then compares its stored prompt with the prompt rendered from that record, not from a fresh read of GitHub; a Task someone else pre-created can't meet that. Before Create, the monitor checks both the `index` and the `full` name for the item, so a mode change between a crash and the next reconcile adopts the existing Task rather than creating a second one. If the record is missing (not found) or doesn't match, the item is recreated in `full` mode, and the record is tombstoned; a transient store error requeues instead. Records for repair and issue Tasks, which have no review record, are pruned when the monitor item they belong to is retired. Context records are not exported: after an import, a review without one is never used as a base, so the next review on that pull request is a full one. Ingestion and parse-back consult a record only when the Task's prompt declares that exact `contextDigest` and the record is bound to that Task's UID, so a `full` Task never reads it.
- **Bound to the Task.** After its own Create succeeds, the controller binds the record to the UID that Create returned and uploads the archive to the existing artifact object store (`internal/artifactcap`) under `artifactcap.Identity{Namespace, TaskID}` with that UID. Only the UID returned by this Create call is ever bound; a Task found on `AlreadyExists` whose record isn't already bound to its UID is never bound, and the monitor recreates that item in `full` at once rather than waiting out the hold deadline. That includes the monitor's own Task after a crash between Create and bind; a Task restored with a new UID fails the same way. The media type is a new `application/vnd.orka.agent-context.v1+tar`. The bundle shares the Task's artifact identity with its workspace snapshot and workspace delta, so it is retired with them through today's identity retirement, which waits for every related external effect to settle (`acp_task_finalizer.go`). That retirement today runs only for Tasks with an execution status; it is extended to Tasks that end before dispatch, such as `AgentContextUnavailable`, so their bundles don't wait for Task deletion. Ingestion and parse-back read the context record instead. Once a Task is ingested, its record shrinks to what parse-back needs, and a record whose Task is gone and that has no review record is pruned. A record that was never bound, because the controller stopped before creating the Task, is pruned after the dispatch hold deadline.
- **Authorized from the controller's record.** The Task also gets an `orka.ai/agent-context` annotation with the record's values, for people reading the Task; the dispatcher never trusts it. Owner references and annotations can be set by anyone who can create Tasks, so dispatch authorizes only from the store record.
- **Admitted by capability.** `GET /v2/capabilities` gains an optional `supportsAgentContext` flag, in the same form as the existing `Supports*` flags (`internal/harness/v2/protocol.go`). A runtime that advertises it promises the materialization rules below. The dispatcher checks it before any runtime mutation; a Task whose prompt declares a `contextDigest` on a runtime without it fails with `AgentContextUnsupported`.
- **Dispatch.** A Task whose prompt declares a `contextDigest` but has no context record at all fails at once, without a hold, so a copied envelope in a gateway or other non-monitor prompt never holds its Session's ordered dispatch. The ACP dispatcher holds only a Task whose record exists, until the record is bound and its upload completes, for at most a fixed deadline. It then checks that the uploaded artifact's namespace, Task identity and archive digest match the record and that the record's `contextDigest` matches the prompt's. Only then does it issue a download capability bound to the archive digest, the same way `prepareRuntimeWorkspace` authorizes the workspace snapshot, and pass the reference and `contextDigest` in a new optional `harnessv2.PromptInput.Context`.
- **Fail closed.** The prompt is frozen in `spec.prompt` when the Task is created, so an `index` prompt must never run without its files. The prompt is trusted only in the restricting direction: a prompt that declares a `contextDigest` with no bound record, a hold that passes its deadline, a runtime without the capability, or any failed dispatch check fails the attempt with reason `AgentContextUnavailable` or `AgentContextUnsupported`, for review, repair and issue Tasks alike. These failures are terminal for the Task, not retried as attempts, and the monitor recreates the item in `full` mode. A store error on that lookup fails closed only for a Task whose prompt declares a digest; other Tasks dispatch as today. A Task whose prompt copies the digest envelope without a record only fails itself, at once. Untrusted text at the end of a gateway or label-triggered prompt could do that deliberately; that is a denial of service against that one Task, accepted because it opens nothing. As a second check, the supervisor reports the `contextDigest` it materialized in a new `omitempty` prompt-result field, sent only when `PromptInput.Context` was supplied, and the review verdict gate refuses `passed` for an `index` prompt unless that report matches. The dispatcher stores the report with the context record bound to the Task's UID, keyed by the prompt attempt that produced it, never in Task status, which other writers can change; the gate uses the report from the attempt whose result it is judging. Today's gate (`repositoryMonitorReviewContextGap`) reads only the prompt, so it gains the result as an input.

**Materialization.** A runtime that advertises `supportsAgentContext`:

1. **Unpacks outside every child-writable path.** The context directory belongs to the RuntimeSession and sits outside the session root that the ownership walks cover, outside the workspace checkout and outside any durable volume. A RuntimePool Pod holds many RuntimeSessions, each with its own child UID and GID, so the bundle must be private to one session as well as read-only. The directory has a random per-session name under a `0711` base, like the session roots `PrepareSessionPaths` creates (`internal/acp/runtime_env.go`), and the supervisor sweeps orphaned context directories when it starts. It and each of its parents are owned by the supervisor and not writable by the ACP child, which can only traverse them. The supervisor downloads the artifact, verifies the archive digest, `index.json` against `contextDigest` and every file against the manifest, and unpacks it accepting only regular files and directories: no symlinks, hard links, devices, absolute paths or `..`. As `ProtectReadOnlySessionWorkspace` does for read-only workspaces, everything is owned by the supervisor with the group set to this session's child GID: files `0440`, directories `0750`. The supervisor can replace `meter.json`, this session's child can only read, and other sessions' children can't read at all. Because the child can write none of these directories, it can't rename, replace or swap anything in them, and the supervisor's capabilities (`CHOWN`, `KILL`, `SETGID` and `SETUID`, `internal/controller/runtime_pool_controller.go`) are enough without change.
2. **Names it to the agent.** It appends one final content block that gives the directory's absolute path. Appending keeps the controller's prompt prefix byte-stable for #1500.
3. **Lets the read tools reach it, and nothing else.** The grant adds read access for the agent's read-only tools (`Read`, `Glob`, and `Grep` where the profile has it) to that directory and nothing more; the filesystem modes keep it read-only whatever a provider's grant allows. The path is fixed for the RuntimeSession and is declared on every session new, resume and load, through ACP's `additionalDirectories` (`internal/acp/protocol.go`) and the provider's own permission settings, such as OpenCode's `external_directory` rule (`workers/acp/supervisor/env.go`), so a session created by an earlier `full` prompt and reused for an `index` prompt can read it too. Every RuntimeSession on a capable runtime gets this entry, including non-monitor sessions, for which the directory stays empty; that is intended, and it is the only access the grant adds. A profile whose agent can't be given that access doesn't advertise the capability.
4. **Empties it at settlement.** The directory is empty when each prompt starts and holds only that prompt's bundle. The supervisor removes the bundle when the prompt settles and the directory when the RuntimeSession is deleted, so nothing reaches the next Task of a session-reused workspace, a suspension snapshot or a workspace delta.
5. **Keeps the meter** (section 4) in the same directory.

**Alternatives:**
- **Inline in the prompt request.** Rejected: `harnessv2.ProtocolLimits.MaxRequestBytes` defaults to 1 MiB.
- **A new Task spec field.** Rejected: it keeps the content in etcd and needs a Task CRD change.
- **A ConfigMap.** Rejected: 1 MiB limit.
- **The harness's existing `artifact_ref` content block** (`internal/harness/v2/prompt.go`). Rejected: it names one artifact for the model to receive as content, which the supervisor refuses today, rather than a bundle the runtime unpacks into a directory for the agent's own tools; `PromptInput.Context` keeps that new behaviour behind its own capability.
- **A `.orka/` directory inside the checkout.** Rejected for the reasons above.
- **An `orka_context_read` broker tool.** It would work identically on every runtime, but it duplicates `Read`, costs a tool definition on every call, and gives no protection that read-only files don't already give.

### 3. Per-role Sessions and the decision list

The index and continued Sessions (#1546) compose rather than compete. Both rest on one mechanism, the delta-first re-review that #1503 asks for: a prompt that leads with what changed since the role last looked and points at files for everything else.

- **What a Session keeps.** A role's Session records each turn's prompt and result. In `index` mode a turn adds an index and a result to that history, not the patches it read. With pushed context, every turn would add the whole diff to the Session, and every later model call would resend it.
- **What a live runtime keeps.** Files an agent read are tool results in the runtime's own conversation. When a RuntimeSession is reused across turns, or a native session is restored, those results stay in that conversation and are resent like any other history until the runtime compacts or the RuntimeSession is replaced. The saving across turns is in the Session's history and in turns that start a new runtime; it is not a promise about a long-lived runtime conversation.
- **Every turn carries the whole index.** `maxMessages` can trim the first turn out of a Session, and #1546 requires that a lost or trimmed Session costs re-reading, not decisions. So every prompt carries the full changed-file index, the delta since that role's last reviewed or repaired head, and the decision list, whether the Task starts fresh or continues a Session. The file index is one line per file, so repeating it is cheap next to the patches it replaces.
- **The decision list is index lines.** In this record the decision list goes to the reviewer only. The decisions #1546 carries in each prompt (the findings ledger, thread answers and repair outcomes) are index entries in the per-run block, with finding bodies in the prompt and other detail in `review/discussion/<n>.md` and `repair/outcomes/<n>.md`. A declined finding keeps its reason in its file, so a later turn reads why rather than re-deciding. If #1546's record gives the repairer a decision list, it states which fields a write role gets.
- **Bundles belong to one Task.** Each turn materializes its own Task's bundle into an emptied context directory (section 2). A path an earlier turn's history names may no longer exist or may hold different content, so the prompt says the current index is the only authority.
- **Roles stay apart.** The reviewer and the repairer read separate bundles built for their own Tasks. Neither bundle carries the other role's runtime transcript, which keeps the reviewer's judgement independent as #1546 requires.

### 4. A meter, as a file

The agent can't see its own spend during a Task. In `index` mode the supervisor keeps `meter.json` in the context directory current:

```json
{"schemaVersion":"orka.agentMeter.v1","contextWindowUsed":0,"contextWindowSize":0,"updatedAt":"..."}
```

- **Live today: context window only.** The supervisor maps ACP `usage_update` events (`workers/acp/supervisor/mapper.go`) to `harnessv2.UsageUpdate`, but the mapping fills only `ContextWindowUsed` and `ContextWindowSize`. Token totals arrive with the final prompt result, which is too late for an agent that checks the meter while it works.
- **Tokens and model calls need new instrumentation.** The meter reports `modelCalls`, `inputTokens`, `outputTokens` and `cachedInputTokens` only for runtimes that emit per-call usage during the prompt. That instrumentation doesn't block the context-window meter; until a runtime has it, those fields are omitted, not zero.
- It is rewritten atomically after each usage update, by writing a new file and renaming it within the context directory, and the prompt says the file exists and asks the agent to check it before reading large files.
- It reports tokens, not money. Pricing and budgets belong to #159.
- Once the `consult` tool lands (#1495), it also reports the advisor uses and tokens left.

A meter tool was rejected for the same prefix-cost reason as section 2. A file the agent reads when it wants costs nothing until it is read.

### 5. `full` or `index`, with `full` as the default

A new RepositoryMonitor field:

```yaml
spec:
  context:
    mode: full        # full | index; default full
    overrides:        # optional, by agent role
      reviewer: index
      repairer: full
```

Until the repair and issue slices ship, validation rejects `index` for any role other than `reviewer`, instead of silently ignoring it. Because a CRD isn't rolled back with the controller, the controller also treats any role and mode pair it doesn't support as `full` at runtime.

Roles are the keys of `spec.agents`: `reviewer`, `triager`, `researcher`, `planner`, `repairer` and `implementer`. Each override is per role, so a monitor can keep `full` for a role whose Agent runs on a weaker model. Two roles that name the same Agent can have different modes. The mode is set only on the monitor; the Agent CRD doesn't change.

`full` is today's prompt. The default stays `full` until both of these hold:
- an evaluation comparing `index` with `full` on the same cases shows equal verdict and localization quality;
- the recall check proposed in #976 shows the same, with defects seeded both in files the delta touches and in files it doesn't, as #1503 asks.

Switching the default to `index` needs the standing evaluation, a replay of recorded cases plus the #976 recall check, to show that quality holds on the review, repair and issue prompts. Changing the default needs a later record.

The context mode is independent of #1546's memory switch (`spec.repair.memory: Fresh | Session`). The four combinations are all valid, and both defaults keep today's behaviour. Measurements report the mode and the memory together, because a continued Session's cost depends on what each turn adds to it.

Even in `index` mode, an item is recreated in `full` mode when:
- the context artifact can't be uploaded;
- dispatch can't deliver the bundle (`AgentContextUnavailable`);
- the runtime doesn't advertise `supportsAgentContext` (`AgentContextUnsupported`);
- the manifest would exceed its bound (section 2);
- the open-findings listing doesn't fit the trailing share (section 7);
- the storage backend doesn't advertise `agentContext.v1`, or the record write fails (Impact section);
- a Task found on `AlreadyExists` has no record bound to its UID (section 2).

Each fallback is recorded on the run. Fallbacks that persist are kept in the same storage family as the context record: an unsupported runtime against the runtime image digest (Impact section), and a manifest over its bound or two consecutive delivery failures of the same kind against the item and head, so the next run doesn't go back to `index`. A single crash between bind and upload, or a single transient store error, costs one `full` review and nothing more: the bundle can't be rebuilt from the record, which holds the manifest and not the file bytes. The `full` Task gets its own name, with a mode suffix added before the name is bounded (`repositoryMonitorBoundedDNSName`), so it never collides with the failed `index` Task or adopts its stored prompt. A failed `index` attempt doesn't count against `maxRepairsPerPR` or `maxRepairsPerHead`.

`#1503`'s `spec.review.incrementalContext` is not added. With `context.mode: index`, an incremental review gets the delta first and every patch as a file. #1503's safety triggers become instructions about which patch files the reviewer must read, and they no longer change the prompt:
- the delta touching more than a set share of the changed lines;
- every Nth round;
- a truncated base;
- an exhaustive pass.

### 6. How it fits the open issues

- **#1503:** decided here, and closed by the review slice. The file index and the patch files are its proposal, generalized to full reviews as its comment asks. Its prompt-size reporting moves into this record's measurement, a Task annotation with the prompt and bundle sizes.
- **#1505:** the discussion index and `review/discussion/<n>.md` are the layout its second comment asks for. Its output fields (`alreadyRaised`, `previouslyRaised`) and its same-head check are unchanged and land in that issue.
- **#1500:** the stable leading part (section 1) is the prefix #1500 asks for. Reordering `full` prompts is #1500's own change; this record leaves `full` prompts as they are.
- **#1546:** section 3. Index-first prompts are what keep a continued Session's history small, and the decision list it carries is part of the index.
- **#1545 and #1502:** #1545 syncs with the base last, once a pull request is otherwise ready. Under #1502's proposal, a head that only merges the base, with nothing left in the pull request's own files once the delta is filtered, keeps the last review, so it builds no review Task and no bundle. Otherwise the incremental index covers only the pull request's own files (ADR 0064, "Incremental reviews cover only the pull request's own files"): base changes to files the pull request also touches still enter the delta, and nothing else does. A conflict repair (#1467) uses the same layout for its input.
- **#1507:** a settled-head repair carries findings, threads and failing checks together. In `index` mode each is one index line plus a file, so combining them doesn't grow the prompt with every round.
- **#1495:** `consult` keeps its own context argument. The advisor can't read the context directory, because it runs in the controller with no workspace, so the agent quotes what it needs.
- **#1542:** the wiki is the namespace-wide counterpart, read through a `wiki_read` Tool that returns an index with no path and a page with one. Its pages live outside the workspace and outlast any one Task, so a Tool is how a Task reaches them; the context directory holds only what one Task needs and is never copied into the wiki.

### 7. How ADR 0064's review-context decisions read in `index` mode

Two 0064 decisions are partly superseded, both only in `index` mode: "Review context budget stays far below the etcd object limit", whose 700 KiB budget and 100-file patch limit bound what can pass but no longer what the bundle carries (below), and "A repair Task's prompt freezes its CI input" (below). The 64 KiB per-patch limit isn't recorded in 0064 and changes the same way. In `index` mode:
- **The prompt budget bounds the index.** "Review context budget stays far below the etcd object limit", "Follow-up review content shares one prompt budget" and "Follow-up deltas share the review context budget" still bound everything in `Task.spec.prompt`, which is now the index rather than the patches. The index lists every changed file (up to today's `repositoryMonitorReviewContextMaxFileEntries` identity entries, from the compare listing), every discussion item and open finding that fits. The leading file index has a fixed reserved share of the budget and is trimmed from the end like the identity entries are today; the trailing block is trimmed within its own share, in this order: discussion entries oldest first, then prior actions, then failing checks, then the decision lines (thread answers and repair outcomes, oldest first), then the repairer's external review threads, oldest first; the threads a repair may reply to are exactly the ones listed. Delta entries are trimmed last, from the end, and any trimmed delta entry sets the delta's truncation flag, so the review can't pass. The open-findings listing is never trimmed below what today's ledger merge recomputes (`repositoryMonitorListOpenFindings` within the 64 KiB cap), so the findings shown are exactly the ones any controller version would treat as shown; if the trailing share can't hold that listing, the Task is created in `full` mode instead. The controller never creates a Task whose prompt exceeds the budget. The context record freezes only the delta lines and findings the prompt actually listed. A trimmed file list sets the same truncation flags, and the verdict gate turns them into a non-passing verdict. The harness's 1 MiB prompt content limit and etcd's object limit apply as before.
- **The same listing, with bundle caps instead of prompt caps.** The bundle is built from the same compare listing and fetch as a `full` prompt (`buildRepositoryMonitorReviewContext`), with the same drift check, compare-listing count check, altered-path and deleted-line checks, and line-count check. What changes is the budget: in `index` mode the bundle's caps (256 KiB per file, 16 MiB in total, and the packing order) replace the prompt's 700 KiB total, its 100-file patch limit (`repositoryMonitorReviewContextMaxFiles`) and its 64 KiB per-patch limit (`repositoryMonitorReviewContextMaxPatchBytes`), and the index envelope is derived from that result. What can pass doesn't change, for the main context or the follow-up delta: the `truncated.files` flag of each `index` envelope is the flag a `full` prompt for the same plan would carry under today's caps (the 700 KiB budget less the follow-up block, 192 KiB for the delta, the 100-file patch limit and the 64 KiB per-patch limit, through `repositoryMonitorReviewContextMarkUnreviewableOmissions`), ORed with any bundle-cap cut. Because the main flag depends on the size of the follow-up block, both flags sit in the trailing per-run block, keeping the leading bytes stable. The verdict gate, `repositoryMonitorReviewSawEveryChange` and #1502's carry-forward read those flags, so a change set that can't pass today can't pass in `index` mode either: the materialized-digest report proves the bundle was delivered, not that the reviewer read it, and the evaluation's cases don't reach those sizes. Lifting that needs a later record, with either a report of which patch files were read in full or evaluation cases above today's caps.
- **Detail files have their own caps.** The per-file and bundle caps in section 2 are new bounds for content that is no longer in the prompt.
- **Coverage stays in the prompt.** "Incremental review coverage comes from the prompt's delta" holds as written. Each delta entry whose patch moved to a file (`"patchOmitted": "file"`) carries `hunks`, the new-side line range of each hunk, computed with `repositoryMonitorHunkHeadRange`, the parser `repositoryMonitorChangedLinesFromFiles` already uses, from the same compare files as the bundle. `repositoryMonitorReviewChangedLines` uses `hunks` for such an entry and keeps today's rule for every other omission. A file is limited to 64 ranges; past that, or when its patch file was cut, the entry carries no `hunks` and counts as fully covered, as a file without a patch does today. The ranges count against `repositoryMonitorReviewDeltaMaxBytes`.
- **A patch in a file is not an omission only when the file is complete.** "Omitted patches fail closed except for pure additions" and "Complete patches must match GitHub's line counts" apply to patch files: a patch moved to a file counts as present only when the file is complete and matches GitHub's counts.
- **"Shown" means the prompt and its bundle.** Decisions that refer to what a review Task "was shown" or what "its prompt listed" read the prompt and its context record, which holds the bundle's manifest, as one input. That covers "Only findings shown to the reviewer can be marked fixed", "Reviews whose Task is gone are not built on", "Listed open findings are sanitized and deterministic" and "Review context places identities before patches". "A repair Task's prompt freezes its CI input" is partly superseded: in `index` mode the CI input is frozen in the context record, not the prompt. "Pre-existing review Tasks are adopted only if byte-identical" keeps its meaning, with the expected prompt rendered from the record bound to the Task's UID rather than rebuilt from GitHub, since the trailing block isn't deterministic across reconciles. "Retried repair handoffs adopt the stored prompt" reads the same frozen evidence back and moves with it when the repair slice ships. Ingestion reads the materialized-digest report from the context record bound to the Task's UID; the review record doesn't change. An `index` review is used as a base only when its context record can be read and, as today, its Task still exists; `full` reviews are based on as today.

### 8. Security

- **Untrusted data.** Everything in the context directory is untrusted data. The prompt says so in the same words it uses for the diff context today, and `index.json` repeats it.
- **Sanitization unchanged for today's inputs.** Content the prompt carries today goes through the same sanitizers in the bundle:
  - `repositoryMonitorReviewContextSanitize` for diff context;
  - `sanitizeRepositoryMonitorReviewText` for review and comment text;
  - `repositoryMonitorEvidenceSanitizedLines` with `redact.SensitiveText` for CI evidence.
- **New inputs, each with its sanitizer and cap.** The bundle also carries content no review prompt has today:
  - **every changed file's patch**, beyond the 700 KiB the prompt allows, through `repositoryMonitorReviewContextSanitize` and the caps in section 2;
  - **the pull request discussion** (#1505): reviews, threads and comments, through `sanitizeRepositoryMonitorReviewText`, one file each under the per-file cap. Only items whose authors pass #1505's filter (`repair.externalComments.allowedBots` and `requireAuthorPermission`, or write permission when external comments are off) are included, and only they can mark a finding as already raised (open question 4);
  - **earlier repair outcomes**, Orka's own stored results, sanitized as they are when published;
  - **issue comments** in `issue/snapshot.md`, which today's issue prompt doesn't carry, through `sanitizeRepositoryMonitorReviewText` under the per-file cap. Only comments whose authors pass the same filter as `repair.externalComments`, or write permission when external comments are off, are included, and for the implementer, a write role, none at all; the issue body and prior actions are carried as today.

  The pull request discussion goes only into the reviewer's bundle, but the reviewer's output reaches a write role: the repair prompt carries the latest review's summary and open findings as `reviewEvidence` (`buildRepositoryMonitorRepairPromptWithCI`). That is why discussion is filtered by author before it enters the bundle, rather than included as context: an unfiltered commenter on a public repository could otherwise steer findings that a repair then acts on and pushes.

  The discussion is read with the monitor's existing GitHub credentials, which never enter the bundle.
- **Only this session's agent can read it, and it can't change it.** The files are readable only by this session's child GID, so another session in the same Pod can't read the bundle. The directory and its parents are supervisor-owned and not writable by the ACP child, which runs under its own UID, so it can't change, move or replace the files, and the digest checks bind what it reads to the record. The bundle never enters the checkout, so it can't reach a workspace delta or a publication except as content the agent chooses to write, as with any prompt text today.
- **A Task writer can't redirect it.** Dispatch authorizes a bundle only from the controller's store record for that Task UID and only for an artifact stored under that Task's identity, never from annotations or owner references. The record is bound only to a Task the monitor's own Create returned, so a Task someone else created gets no bundle.
- **Unchanged:** a validation run prepares its own workspace in its own Pod, without the bundle, and Task readers see the same repository data as today: what the agent reads from the context directory can appear in its execution events, as the prompt's content does today, and that now includes discussion and patches beyond today's 700 KiB budget.

## Open questions

1. **One field or two.** `spec.context.mode` (this record) and `spec.repair.memory` (#1546) are separate switches. Should they stay separate, or become one `spec.agentContext` block with `mode` and `memory`? Recommendation: keep them separate and evaluate them together, since each is useful alone.
2. **Where the reviewer's memory switch lives.** #1546 gives the reviewer a Session too, but its field sits under `spec.repair`. That belongs to #1546's record; this one needs only that the context mode is set per role.
3. **Which runtimes get live token usage first.** The context-window meter ships with the review slice; its token fields depend on per-call usage from each built-in runtime. Recommendation: add them per runtime as each one reports them, starting with the runtime used for review.
4. **Unfiltered discussion as reviewer context.** #1505's widened design gives the reviewer every review, thread and comment, with the author filter deciding only what can mark a finding already raised. This record includes only filtered authors, because findings reach the repairer through `reviewEvidence`. Should unfiltered items be added back as context, with findings that rely on them framed as untrusted before they reach the repairer? Recommendation: not in the first slice; measure first whether filtered discussion already prevents repeated findings.

## Consequences

- An `index` review prompt shrinks from the full diff to the instructions, schema and index.
- Reading has its own cost. A patch the agent reads becomes a tool result in the runtime's conversation and is resent on later model calls like any other, subject to prompt caching and compaction. The saving is the detail it never reads, and detail read late in a Task enters fewer calls. A reviewer that reads every patch saves little within one Task.
- Across turns of a continued Session the Session's history grows by an index and a result per turn instead of the diff. A reused runtime conversation still holds what the agent read (section 3).
- The reviewer now does the reading itself. A careless reviewer can skip files. That's why `full` stays the default, and why the truncation rules and the `#976` recall check gate the switch.
- Context moves out of `spec.prompt`. Large diffs no longer sit in etcd, and the 700 KiB prompt cap no longer limits review coverage.
- New surfaces to maintain:
  - an artifact media type;
  - a harness `PromptInput` field;
  - a `supportsAgentContext` capability, and a supervisor materializer for a per-session context directory outside the checkout, granted to the read-only tools alone;
  - a context record per `index` Task, written before the Task, and a bounded dispatch hold until its upload completes;
  - a prompt-result field for the materialized `contextDigest`, and a verdict gate that reads it;
  - new `index` envelope schemas and markers, read alongside today's;
  - per-call usage reporting in the supervisor, for the meter's token fields;
  - `hunks` line ranges in `index` delta entries;
  - one RepositoryMonitor field;
  - a context record type, its methods and an `agentContext.v1` capability in the storage contract (`pkg/storage/v1`), with no export family;
  - identity retirement for Tasks that end before dispatch.
- Weaker models may keep `full` per role. This record makes no claim that `index` suits them.

## Impact on existing installations

None by default. `spec.context.mode` defaults to `full`, which is today's prompt, and an unset field keeps it.

- **Storage backends.** Out-of-tree backends reach the controller through the wire client, where a Go interface check can't see what the remote adapter implements. So the context record is admitted the way export is: a new capability string (`agentContext.v1`) in the backend's `Describe` capabilities, alongside `export.v1`. A backend that doesn't advertise it keeps the monitor in `full` mode and sets a status condition saying why. On the record write, unimplemented, incompatible or too-large errors also fall back to `full` rather than requeueing. The record is not part of export or import, so `exportSchemas`, `BeginImportRequest.Validate` and the conformance suite's family list are unchanged; the new methods sit behind the optional capability, so `ContractRevision` doesn't change for backends that don't advertise it.
- **Runtime versions.** The harness decodes JSON strictly in both directions. `PromptInput.Context` and the prompt-result digest are `omitempty` and sent only for `index` Tasks, and `supportsAgentContext` follows the existing `Supports*` flags. An older supervisor rejects a prompt that carries `PromptInput.Context`, which fails closed, and an older controller can't decode a newer runtime's capabilities. So runtime images are never upgraded ahead of the controller, and they roll back together, as for any harness field.
- **Runtimes without support.** An `index` Task on a runtime that doesn't advertise `supportsAgentContext` fails once as `AgentContextUnsupported`; the monitor records that against the runtime image digest, and later Tasks on that image start in `full` until the image changes. Opting in changes only Tasks the monitor creates after the change; existing Tasks keep their stored prompts. Upgrading needs the updated RepositoryMonitor CRD applied before the controller, as for any CRD field.

Rolling back after opting in: an older controller can't read `index` envelopes, so an `index` review it finishes is never `passed`, but its dispatcher would run in-flight `index` Tasks without their files. Write Tasks are worse: an older dispatcher would run an `index` repair or implementation without its files, and it could push. So write roles get `index` only in a release after one whose dispatcher, supervisor and ingestion already refuse any `index` envelope whose schema and role they don't handle end to end, delivery and parse-back alike. Rolling back one release then lands on a version that fails those Tasks closed, by construction rather than by a manual step. That ordering gates the repair and issue slices. As a backstop inside the prompt, every `index` prompt tells the agent that a missing context directory or `index.json`, or an `index.json` whose digest doesn't match `contextDigest`, means it stops with a failure result and changes nothing. Before rolling back further than one release, or to a release older than the first slice, set `spec.context.mode: full` and let in-flight `index` Tasks finish or delete them.
