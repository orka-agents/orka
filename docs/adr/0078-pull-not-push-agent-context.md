# 78. Pull, not push: agent context for repository monitor Tasks

Date: 2026-12-04

## Status

Proposed. This record covers the prompts that the RepositoryMonitor controller writes for its review, repair, issue plan and issue implementation Tasks. It sets the layout and delivery of the context those Tasks read on demand.

Related records:
- The `consult` tool in [ADR 0073](0073-agent-advisor-consult-tool.md) is unchanged.
- The baseline validation in [ADR 0077](0077-repository-monitor-baseline-validation.md) is unchanged.
- The default stays the full prompt used today until an evaluation shows the index keeps review quality.
- The first implementation covers the `spec.context` field, the context delivery path and the review prompt. The repair and issue prompts and the meter (section 3) follow only if the standing evaluation shows that `index` mode holds.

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

The reviewer can already pull context. Its workspace is a read-only checkout of the head, and its tools are `Read`, `Glob`, `Grep` and `LS` on `/workspace/**` (`readOnlyAgentAllowedTools` in `internal/controller/job_builder.go`). On OpenCode the effective preset is `Read` and `Glob` only (`effectiveACPAllowedTools`). The checkout has no Git metadata, so the agent can't produce the diff itself. That's the one part of the context it can't fetch for itself.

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
   - **Changed files:** status, added and removed lines, `patchFile`. In incremental mode, delta files come first and are marked `changedSince: <sha>`.
   - **Findings:** ID, priority, `path:line`, status and title.
   - **Threads, reviews and comments:** ID, author, head SHA for reviews, `path:line`, resolution state and the first 80 characters.
   - **Failing checks:** name, conclusion and `evidenceFile`.
   - **For issue Tasks:** the issue snapshot and each prior action, with its file.

The index stays inside the existing JSON envelopes, so the controller's parse-back keeps working (`repositoryMonitorReviewPromptContext`, `repositoryMonitorExternalThreadsFromPrompt`, `repositoryMonitorRepairCIInputFromPrompt`, `repositoryMonitorReviewPromptMatchesExpected`). The bulky fields leave the envelope:
- a moved patch is marked `"patchOmitted": "file"` with its `patchFile`;
- moved thread bodies and evidence text become `bodyFile` and `evidenceFile`.

The envelope also gains `contextDigest`, the SHA-256 of the context bundle (section 2). Comparing prompts therefore still binds the content the agent reads.

Prompt layout follows #1500:
1. static instructions;
2. the output schema, with per-head values described, not filled in;
3. the index;
4. a short trailing block with the per-run values the result must echo.

The index for a head is deterministic, so a retry, a same-head re-review or an exhaustive pass on that head sends the same leading bytes.

### 2. Workspace files, not new tools

Detail moves into read-only files under a fixed `.orka/` directory at the agent's working directory:

```
.orka/
  index.json                      # the prompt index, machine-readable, with each file's size and SHA-256
  meter.json                      # section 3
  review/patches/<n>.patch        # one changed file's patch; <n> is its index position
  review/delta/<n>.patch          # incremental delta, same numbering
  review/findings/<id>.md         # earlier findings from the ledger
  review/discussion/<id>.md       # reviews, threads and comments (#1505)
  repair/threads/<id>.md          # external review threads in the repair input
  repair/checks/<n>.log           # sanitized failing-check evidence
  issue/snapshot.md               # issue body and comments at snapshotDigest
  issue/actions/<n>.md            # prior triage, research, plan and implementation outputs
```

- **Numbered paths.** Paths use the index position or a stable ID, never a repository path or a GitHub-supplied name. An attacker-controlled file name can't steer a path, and `Glob` on `.orka/**` lists everything without `Grep`, which OpenCode's preset lacks.
- **Bounds.** Each file is capped at 256 KiB. A larger item is cut at a line boundary, marked truncated, and its index entry says so. The bundle is capped at 16 MiB. Because the bundle is no longer bounded by prompt size, it can carry every changed file's patch rather than the 700 KiB the prompt allows today. Above 16 MiB the index marks the remainder as omitted, and today's truncation rules apply (a truncated file list can't give `passed`).
- **No new tool for reading.** The agents already know `Read`/`Glob`/`Grep`, every built-in runtime has them, and a new tool definition would add prefix cost to every call. Reading files is the pull mechanism.

**Delivery.** A content-addressed context artifact:

- **Building and uploading.** When the controller creates a monitor Task in `index` mode, it builds the bundle as a tar archive and uploads it to the existing artifact object store (`internal/artifactcap`). The media type is a new `application/vnd.orka.agent-context.v1+tar`. The upload is bound to the namespace and the monitor's UID.
- **The Task.** The controller creates the Task with the annotation `orka.ai/agent-context` holding the digest and size.
- **Dispatch.** The ACP dispatcher honours the annotation only on Tasks controlled by a RepositoryMonitor. It issues a download capability bound to that digest, the same way `prepareRuntimeWorkspace` authorizes the workspace snapshot, and passes the reference in a new optional `harnessv2.PromptInput.Context`.
- **Materializing.** The supervisor downloads the artifact with the existing materializer, checks the digest and unpacks it into `.orka/`:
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

### 3. A meter, as a file

The supervisor already receives ACP `usage_update` events (`workers/acp/supervisor/mapper.go`) and maps them to `harnessv2.UsageUpdate`, which carries input, output and cached-input tokens and the context window used and size. In `index` mode it keeps `.orka/meter.json` current:

```json
{"schemaVersion":"orka.agentMeter.v1","modelCalls":7,"inputTokens":0,"outputTokens":0,"cachedInputTokens":0,
 "contextWindowUsed":0,"contextWindowSize":0,"updatedAt":"..."}
```

- It is rewritten atomically after each usage update, and a field is omitted when the runtime doesn't report it.
- The prompt says the file exists and asks the agent to check it before reading large files.
- It reports tokens, not money. Pricing and budgets belong to #159.
- Once #1495 lands, it also reports the advisor uses and tokens left.

A meter tool was rejected for the same prefix-cost reason as section 2. A file the agent reads when it wants costs nothing until it is read.

### 4. `full` or `index`, with `full` as the default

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

Even in `index` mode, a Task falls back to `full` when:
- the context artifact can't be uploaded;
- the checkout has `.orka/`;
- the Agent's runtime is outside the built-in set.

Each fallback is recorded on the run.

`#1503`'s `spec.review.incrementalContext` is not added. With `context.mode: index`, an incremental review gets the delta first in the index and every patch as a file. #1503's safety triggers become instructions about which patch files the reviewer must read, and they no longer change the prompt:
- the delta touching more than a set share of the changed lines;
- every Nth round;
- a truncated base;
- an exhaustive pass.

### 5. How it fits the open issues

- **#1503:** decided here, and closed by the review slice. The file index and the patch files are its proposal, generalized to full reviews as its comment asks. Its prompt-size reporting moves into this record's measurement, a Task annotation with the prompt and bundle sizes.
- **#1505:** the discussion index and `review/discussion/<id>.md` are the layout its second comment asks for. Its output fields (`alreadyRaised`, `previouslyRaised`) and its same-head check are unchanged and land in that issue.
- **#1500:** an index prompt is small and deterministic for a head, so the stable prefix #1500 asks for is the whole static part plus the index. Its reordering applies to `full` mode too.
- **#1495:** `consult` keeps its own context argument. The advisor can't read `.orka/`, because it runs in the controller with no workspace, so the agent quotes what it needs. The meter shows advisor usage once #1495 lands.
- **#1507:** a settled-head repair carries findings, threads and failing checks together. In `index` mode each is one index line plus a file, so combining them doesn't grow the prompt with every round.

### 6. Security

- **Untrusted data.** Everything under `.orka/` is untrusted data. The prompt says so in the same words it uses for the diff context today, and `index.json` repeats it.
- **No credentials, and sanitization unchanged.** The bundle is built from the same values the prompt carries today, passed through the same sanitizers:
  - `repositoryMonitorReviewContextSanitize` for diff context;
  - `sanitizeRepositoryMonitorReviewText` for review and comment text;
  - `repositoryMonitorEvidenceSanitizedLines` with `redact.SensitiveText` for CI evidence.

  Nothing new is fetched for the bundle, so no credential can reach it that couldn't reach the prompt.
- **The agent can't change it.** Read-only permissions, the digest check and the ACP child's separate UID keep the agent from changing what the controller sent.
- **Unchanged:** the validation container gets its own checkout, without `.orka/`, and Task readers can see no more than they can see in `spec.prompt` today.

## Consequences

- An `index` review prompt shrinks from the full diff to the instructions, schema and index. The agent pays for a patch only when it reads it, and only once per read rather than on every call.
- The reviewer now does the reading itself. A careless reviewer can skip files. That's why `full` stays the default, and why the truncation rules and the `#976` recall check gate the switch.
- Context moves out of `spec.prompt`. Large diffs no longer sit in etcd, and the 700 KiB prompt cap no longer limits review coverage.
- New surfaces to maintain:
  - an artifact media type;
  - a harness `PromptInput` field;
  - a supervisor materializer path;
  - a publication exclusion in the supervisor's workspace delta;
  - one RepositoryMonitor field.
- Weaker models may keep `full` per role. This record makes no claim that `index` suits them.
