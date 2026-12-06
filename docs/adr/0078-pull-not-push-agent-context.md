# 78. Pull, not push: agent context for repository monitor Tasks

Date: 2026-12-06

## Status

Proposed. This record covers the prompts that the RepositoryMonitor controller writes for its review, repair, issue plan and issue implementation Tasks. It sets the layout and delivery of the context those Tasks read on demand, and how that layout composes with per-role Sessions (#1546).

- The default stays the full prompt used today until an evaluation shows the index keeps review quality.
- The first implementation covers the `spec.context` field, the context delivery path and the review prompt. The repair and issue prompts and the meter (section 4) follow only if the standing evaluation shows that `index` mode holds.
- In `index` mode only, it supersedes three of [ADR 0064](0064-code-comment-decisions-controller.md)'s decisions on review context size (section 7). On acceptance, 0064's Status and the index table record that.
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

The reviewer can already pull context. Its workspace is a read-only checkout of the head, and its tools are `Read`, `Glob`, `Grep` and `LS` on `/workspace/**` (`readOnlyAgentAllowedTools` in `internal/controller/job_builder.go`). On OpenCode the effective preset is `Read` and `Glob` only (`effectiveACPAllowedTools` in `acp_runtime_profile.go`). The checkout has no Git metadata, so the agent can't produce the diff itself. That's the one part of the context it can't fetch for itself.

Repair works in steps that forget each other (#1546). The review Task has no Session, and the repair Task's per-branch Session has `append: false` (`createRepositoryMonitorRepairTaskWithEvidence`), so no Task sees an earlier one's work. #1546 proposes one Session per role per pull request, continued with `sessionRef.append: true`, where each prompt carries only what changed since that role's last turn plus a short list of the decisions the monitor already stores. A Session's history is resent on every model call, so what each turn adds to it matters as much as what the first turn sends. Orka Sessions keep the user-visible history, each turn's prompt and result, while runtime-native transcripts are execution projections that can be discarded or replaced ([ADR 0020](0020-gateway-session-canonical-history.md)).

Two external results point the same way:
- **Freehand (arXiv 2612.02442):** a minimal harness (bash, a transcript and a meter) beat first-party harnesses at about half the cost. The result reverses for weaker models.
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
   - **Delta:** in incremental mode, the changed-file entries the delta touches, each with its `deltaFile` and `changedSince: <sha>`.
   - **Decisions:** the findings ledger (ID, priority, `path:line`, status and title), thread answers and repair outcomes (section 3).
   - **Threads, reviews and comments:** ID, author, head SHA for reviews, `path:line`, resolution state and the first 80 characters.
   - **Failing checks:** name, conclusion and `evidenceFile`.
   - **For issue Tasks:** the issue snapshot and each prior action, with its file.

The index stays inside the existing JSON envelopes, so the controller's parse-back keeps working (`repositoryMonitorReviewPromptContext`, `repositoryMonitorExternalThreadsFromPrompt`, `repositoryMonitorRepairCIInputFromPrompt`, `repositoryMonitorReviewPromptMatchesExpected`). The bulky fields leave the envelope:
- a moved patch is marked `"patchOmitted": "file"` with its `patchFile`;
- moved thread bodies and evidence text become `bodyFile` and `evidenceFile`.

The envelope also gains `contextDigest`, the SHA-256 of the context bundle (section 2). Comparing prompts therefore still binds the content the agent reads. Where parse-back today reads frozen input from the prompt, such as a repair Task's CI input, it reads the bundle that `contextDigest` names.

**Prompt layout, stable part first** (#1500). Only content that is fixed for a base and head goes in the leading part:
1. static instructions;
2. the output schema, with per-head values described, not filled in;
3. the changed-file index for `base...head`, in compare order and numbered by that order.

Everything that can change without a new head goes in a trailing per-run block: the delta entries and `changedSince`, the decisions, the discussion, failing checks, prior issue actions, `contextDigest`, and the values the result must echo. A retry, a same-head re-review or an exhaustive pass on the same base and head therefore sends the same leading bytes, while findings, threads and CI state move freely behind them.

### 2. Workspace files, not new tools

Detail moves into read-only files under a fixed `.orka/` directory at the agent's working directory:

```
.orka/
  index.json                      # the prompt index, machine-readable, with each file's size and SHA-256
  meter.json                      # section 4
  review/patches/<n>.patch        # one changed file's patch; <n> is its index position
  review/delta/<n>.patch          # incremental delta, same numbering
  review/findings/<id>.md         # findings from the ledger
  review/discussion/<id>.md       # reviews, threads and comments (#1505)
  repair/threads/<id>.md          # external review threads in the repair input
  repair/checks/<n>.log           # sanitized failing-check evidence
  repair/outcomes/<n>.md          # earlier repair outcomes for this pull request (section 3)
  issue/snapshot.md               # issue body and comments at snapshotDigest
  issue/actions/<n>.md            # prior triage, research, plan and implementation outputs
```

- **Numbered paths.** Paths use the index position or a stable ID, never a repository path or a GitHub-supplied name. An attacker-controlled file name can't steer a path, and `Glob` on `.orka/**` lists everything without `Grep`, which OpenCode's preset lacks.
- **Bounds.** Each file is capped at 256 KiB. A larger item is cut at a line boundary, marked truncated, and its index entry says so. The bundle is capped at 16 MiB. Because the bundle is no longer bounded by prompt size, it can carry every changed file's patch rather than the 700 KiB the prompt allows today. Above 16 MiB the index marks the remainder as omitted, and today's truncation rules apply (a truncated file list can't give `passed`).
- **No new tool for reading.** The agents already know `Read`/`Glob`/`Grep`, every built-in runtime has them, and a new tool definition would add prefix cost to every call. Reading files is the pull mechanism.

**Delivery.** A content-addressed context artifact:

- **Building and uploading.** When the controller creates a monitor Task in `index` mode, it builds the bundle as a tar archive and uploads it to the existing artifact object store (`internal/artifactcap`). The media type is a new `application/vnd.orka.agent-context.v1+tar`. The upload is bound to the namespace and the monitor's UID.
- **The Task.** The controller creates the Task with the annotation `orka.ai/agent-context` holding the digest and size. The digest must equal the prompt's `contextDigest`; adopting a pre-existing Task already requires a byte-identical spec, and it now also requires a matching annotation.
- **Dispatch.** The ACP dispatcher honours the annotation only on Tasks controlled by a RepositoryMonitor, only when it matches the prompt's `contextDigest`, and only on a runtime whose `GET /v2/capabilities` advertises agent-context support. It issues a download capability bound to that digest, the same way `prepareRuntimeWorkspace` authorizes the workspace snapshot, and passes the reference in a new optional `harnessv2.PromptInput.Context`.
- **Materializing.** For each prompt, the supervisor downloads the artifact with the existing materializer, checks the digest and unpacks it into a fresh `.orka/`, replacing any bundle an earlier turn of the same RuntimeSession left:
  - files `0444` and directories `0555`, owned by the supervisor;
  - no symlinks, devices or `..` components;
  - so the ACP child, which runs under its own UID, can read the files but not change them.

**Alternatives for delivery:**
- **Inline in the prompt request.** Rejected: `harnessv2.ProtocolLimits.MaxRequestBytes` defaults to 1 MiB.
- **A new Task spec field.** Rejected: it keeps the content in etcd and needs a Task CRD change.
- **A ConfigMap.** Rejected: 1 MiB limit.

**Collisions and publication:**
- **A repository that already has `.orka/`.** If the checkout already has `.orka/` at the working directory, the supervisor refuses to materialize, the attempt fails with reason `AgentContextPathConflict`, and the monitor retries that item in `full` mode.
- **Write Tasks** (repair and implementation). The supervisor builds the workspace delta with `workspacedelta.BuildWithLimitsContext` (`workers/acp/supervisor/prompt_handlers.go`) and leaves the materialized `.orka/` out of it. It does this only when it materialized a context, so the publisher's path rules (`validateWorkspacePath` in `internal/publisher/artifact.go`) stay as they are. A repository that tracks its own `.orka/` still publishes changes there, in `full` mode.

**One narrow broker tool was considered and not added:** `orka_context_read`. It would work identically on every runtime, but it duplicates `Read`, costs a tool definition on every call, and gives no protection that read-only files don't already give.

### 3. Per-role Sessions and the decision list

The index and continued Sessions (#1546) compose rather than compete. Both rest on one mechanism, the delta-first re-review that #1503 asks for: a prompt that leads with what changed since the role last looked and points at files for everything else.

- **What a Session keeps.** A role's Session records each turn's prompt and result (ADR 0020). In `index` mode a turn adds an index and a result to that history, not the patches it read. Files an agent read are tool results in the runtime-native transcript, which can be discarded when the RuntimeSession is replaced. With pushed context, every turn would add the whole diff to the Session, and every later model call would resend it.
- **Every turn carries the whole index.** `maxMessages` can trim the first turn out of a Session, and #1546 requires that a lost or trimmed Session costs re-reading, not decisions. So every prompt carries the full changed-file index, the delta since that role's last reviewed or repaired head, and the decision list, whether the Task starts fresh or continues a Session. The file index is one line per file, so repeating it is cheap next to the patches it replaces.
- **The decision list is index lines.** The decisions #1546 carries in each prompt (the findings ledger, thread answers and repair outcomes) are index entries in the per-run block, with detail in `review/findings/<id>.md`, `review/discussion/<id>.md` and `repair/outcomes/<n>.md`. A declined finding keeps its reason in its file, so a later turn reads why rather than re-deciding.
- **Bundles belong to one Task.** Each turn materializes its own Task's bundle (section 2). A path an earlier turn's history names may no longer exist or may hold different content, so the prompt says the current index is the only authority, and `index.json` carries the bundle's `contextDigest`. Write RuntimeSessions are already recreated from the verified branch after publication, so a repair turn always starts from a clean checkout plus its own bundle.
- **Roles stay apart.** The reviewer and the repairer read separate bundles built for their own Tasks. Neither bundle carries the other role's runtime transcript, which keeps the reviewer's judgement independent as #1546 requires.

### 4. A meter, as a file

The agent can't see its own spend during a Task. In `index` mode the supervisor keeps `.orka/meter.json` current:

```json
{"schemaVersion":"orka.agentMeter.v1","contextWindowUsed":0,"contextWindowSize":0,"updatedAt":"..."}
```

- **Live today: context window only.** The supervisor maps ACP `usage_update` events (`workers/acp/supervisor/mapper.go`) to `harnessv2.UsageUpdate`, but the mapping fills only `ContextWindowUsed` and `ContextWindowSize`. Token totals arrive with the final prompt result, which is too late for an agent that checks the meter while it works.
- **Tokens and model calls need new instrumentation first.** The meter reports `modelCalls`, `inputTokens`, `outputTokens` and `cachedInputTokens` only for runtimes that emit per-call usage during the prompt. That instrumentation is a prerequisite of this slice; until a runtime has it, those fields are omitted, not zero.
- It is rewritten atomically after each usage update, and the prompt says the file exists and asks the agent to check it before reading large files.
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

Roles are the keys of `spec.agents`: `reviewer`, `triager`, `researcher`, `planner`, `repairer` and `implementer`. Each override is per role, and each role names one Agent, so it is in effect per Agent and lets a monitor keep `full` for an Agent on a weaker model. The mode is set only on the monitor; the Agent CRD doesn't change.

`full` is today's prompt. The default stays `full` until both of these hold:
- an evaluation comparing `index` with `full` on the same cases shows equal verdict and localization quality;
- the recall check proposed in #976 shows the same, with defects seeded both in files the delta touches and in files it doesn't.

Switching the default to `index` needs the standing evaluation, a replay of recorded cases plus the #976 recall check, to show that quality holds on the review, repair and issue prompts. Changing the default needs a later record.

The context mode is independent of #1546's memory switch (`spec.repair.memory: Fresh | Session`). The four combinations are all valid, and both defaults keep today's behaviour. Measurements report the mode and the memory together, because a continued Session's cost depends on what each turn adds to it.

Even in `index` mode, a Task falls back to `full` when:
- the context artifact can't be uploaded;
- the checkout has `.orka/`;
- the Agent's runtime is outside the built-in set;
- the runtime doesn't advertise agent-context support.

Each fallback is recorded on the run.

`#1503`'s `spec.review.incrementalContext` is not added. With `context.mode: index`, an incremental review gets the delta first and every patch as a file. #1503's safety triggers become instructions about which patch files the reviewer must read, and they no longer change the prompt:
- the delta touching more than a set share of the changed lines;
- every Nth round;
- a truncated base;
- an exhaustive pass.

### 6. How it fits the open issues

- **#1503:** decided here, and closed by the review slice. The file index and the patch files are its proposal, generalized to full reviews as its comment asks. Its prompt-size reporting moves into this record's measurement, a Task annotation with the prompt and bundle sizes.
- **#1505:** the discussion index and `review/discussion/<id>.md` are the layout its second comment asks for. Its output fields (`alreadyRaised`, `previouslyRaised`) and its same-head check are unchanged and land in that issue.
- **#1500:** the stable leading part (section 1) is the prefix #1500 asks for. Its reordering applies to `full` mode too.
- **#1546:** section 3. Index-first prompts are what keep a continued Session's history small, and the decision list it carries is part of the index.
- **#1545 and #1502:** a head that only merges the base keeps the last review, so it builds no review Task and no bundle. When the next review runs, the incremental index covers only the pull request's own files (ADR 0064, "Incremental reviews cover only the pull request's own files"), so a base sync never inflates the delta. A conflict repair (#1467) uses the same layout for its input.
- **#1507:** a settled-head repair carries findings, threads and failing checks together. In `index` mode each is one index line plus a file, so combining them doesn't grow the prompt with every round.
- **#1495:** `consult` keeps its own context argument. The advisor can't read `.orka/`, because it runs in the controller with no workspace, so the agent quotes what it needs.
- **#1542:** the wiki is the namespace-wide counterpart, read through a `wiki_read` Tool that returns an index with no path and a page with one. Its pages live outside the workspace and outlast any one Task, so a Tool is how a Task reaches them; `.orka/` holds only what one Task needs and is never copied into the wiki.

### 7. What this changes in ADR 0064

In `index` mode, three of ADR 0064's decisions no longer hold, because review detail leaves `Task.spec.prompt`:
- **"Review context budget stays far below the etcd object limit":** the 700 KiB budget bounds only `full` prompts. In `index` mode, patches are bounded by the per-file and bundle caps in section 2.
- **"Follow-up review content shares one prompt budget":** in `index` mode the context, delta and open findings are files with their own caps, not shares of one prompt budget.
- **"Follow-up deltas share the review context budget":** likewise.

Decisions that refer to what a review Task "was shown" or what "its prompt listed" keep their meaning, with the prompt and the bundle its `contextDigest` names read as one input. That covers "Only findings shown to the reviewer can be marked fixed", "Incremental review coverage comes from the prompt's delta", "Reviews whose Task is gone are not built on", "Listed open findings are sanitized and deterministic", "Review context places identities before patches" and "A repair Task's prompt freezes its CI input". Ingestion recomputes coverage from the bundle, and a review whose bundle can no longer be read is never used as a base, like a review whose Task is gone.

### 8. Security

- **Untrusted data.** Everything under `.orka/` is untrusted data. The prompt says so in the same words it uses for the diff context today, and `index.json` repeats it.
- **No credentials, and sanitization unchanged.** The bundle is built from the same values the prompt carries today, passed through the same sanitizers:
  - `repositoryMonitorReviewContextSanitize` for diff context;
  - `sanitizeRepositoryMonitorReviewText` for review and comment text;
  - `repositoryMonitorEvidenceSanitizedLines` with `redact.SensitiveText` for CI evidence.

  Nothing new is fetched for the bundle, so no credential can reach it that couldn't reach the prompt.
- **The agent can't change it.** Read-only permissions, the digest check and the ACP child's separate UID keep the agent from changing what the controller sent.
- **The annotation can't redirect it.** The dispatcher honours `orka.ai/agent-context` only on monitor-controlled Tasks whose prompt names the same digest, so a Task writer can't point a monitor Task at another bundle.
- **Unchanged:** a validation run prepares its own workspace in its own Pod, without `.orka/`, and Task readers can see no more than they can see in `spec.prompt` today.

## Open questions

1. **One field or two.** `spec.context.mode` (this record) and `spec.repair.memory` (#1546) are separate switches. Should they stay separate, or become one `spec.agentContext` block with `mode` and `memory`? Recommendation: keep them separate and evaluate them together, since each is useful alone.
2. **Where the reviewer's memory switch lives.** #1546 gives the reviewer a Session too, but its field sits under `spec.repair`. That belongs to #1546's record; this one needs only that the context mode is set per role.
3. **Which runtimes get live token usage first.** The meter's token fields depend on per-call usage from each built-in runtime. Recommendation: ship the context-window meter with the review slice, and add token fields per runtime as each one reports them.
4. **The `.orka/` path.** A fixed path with a `full` fallback on conflict, or a configurable path? Recommendation: fixed, until a repository that tracks `.orka/` needs otherwise.

## Consequences

- An `index` review prompt shrinks from the full diff to the instructions, schema and index.
- Reading has its own cost. A patch the agent reads becomes a tool result in the runtime's conversation and is resent on later model calls like any other, subject to prompt caching and compaction. The saving is the detail it never reads, and detail read late in a Task enters fewer calls. A reviewer that reads every patch saves little within one Task.
- Across turns of a continued Session the saving compounds, because each turn adds an index and a result to the Session's history instead of the diff.
- The reviewer now does the reading itself. A careless reviewer can skip files. That's why `full` stays the default, and why the truncation rules and the `#976` recall check gate the switch.
- Context moves out of `spec.prompt`. Large diffs no longer sit in etcd, and the 700 KiB prompt cap no longer limits review coverage.
- New surfaces to maintain:
  - an artifact media type;
  - a harness `PromptInput` field;
  - a supervisor materializer path;
  - per-call usage reporting in the supervisor, for the meter's token fields;
  - a publication exclusion in the supervisor's workspace delta;
  - one RepositoryMonitor field.
- Weaker models may keep `full` per role. This record makes no claim that `index` suits them.

## Impact on existing installations

None by default. `spec.context.mode` defaults to `full`, which is today's prompt, and an unset field keeps it. The new `PromptInput.Context` field is optional, so a supervisor that predates it never sees a bundle, and the controller falls back to `full` on a runtime that doesn't advertise agent-context support. Opting in changes only Tasks the monitor creates after the change; existing Tasks keep their stored prompts. Upgrading needs the updated RepositoryMonitor CRD applied before the controller, as for any CRD field.
