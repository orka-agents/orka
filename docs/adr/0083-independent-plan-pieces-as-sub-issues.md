# 83. File a split plan's independent pieces as sub-issues, and implement them once a maintainer approves the split

Date: 2026-12-10

## Status

Proposed. This record decides how a repository monitor turns a plan that splits an issue into independent pieces into GitHub sub-issues of that issue, how a maintainer approves the split before any piece is implemented, and when the monitor closes the original issue. [#1699] implements it.

- It refines [ADR 0082](0082-owned-pull-request-loop.md), which is also Proposed and decides [#1544] and [#1546]. 0082 sends pieces that build on each other to a stack of pull requests (section 7) and keeps the decompose action "for work that really is independent" (its Alternatives considered). This record decides that independent case. It changes no 0082 rule, narrows that Alternatives entry, and follows 7.2: as a plan with more than one layer waits for a person's `implement`, a split waits for a maintainer's `implement` before any piece starts (section 5). The pull request that adds this record also adds a line to 0082's Status pointing here, and a row to the index.
- It restates or adapts for issues what it borrows from 0082, so it can be built before 0082's slices land: one schema-versioned result object (0082 2.4), no marker without its author (1.5), and retries of forge errors (6.1, 6.2). If 0082's section 7, its entry on the decompose action, or 1.5, 2.4, 6.1 or 6.2 change, this record is revisited.
- Everything but one part is opt-in per monitor: `spec.issueWorkflow.decomposition.mode` defaults to `Off`, which keeps today's decomposition behaviour. One part applies to every monitor: label intake stops treating the implement label as a command when a bot adds it to an issue (section 5). It ships a release before any monitor labels children.
- It adds no readiness gate, no runtime capability and no storage `ContractRevision` change. It needs two things from the forge, which the controller checks before it relies on them and reports in a monitor condition rather than assuming: creating an issue as a sub-issue of another, and, for labels and `Implement`, a forge credential that is a GitHub App installation token.

Line references are to `main` at `5ae82d4`. Paths without a directory are in `internal/controller/`.

## Context

### A plan that splits an issue stops the workflow

- An `implement` command on a monitor that requires a plan runs a plan Task first (`repositorymonitor_issue_actions.go:208-219`). Only a plan whose status is `ready` queues the implementation (`repositoryMonitorPlanReadyVerdict`, `:1483-1490`, called from `advanceRepositoryMonitorImplementAfterPlan`, `:1438-1472`). The plan schema, `orka.issuePlan.v1` (`:736`), has no way to say "split this", so a planner that wants to split returns `blocked` or `needs_human`, and the issue is blocked with that status as its skip reason (`:1339-1343`).
- An implementer that finds a ready plan too broad is told to return `blocked` or `needs_human` and say that the issue should be decomposed (`:738`). The status comment has a hint for the decompose operation, but only for a skip reason, `implementation_plan_requires_decomposition`, that no code sets (`:2782-2784`).
- The `decompose` intent runs the planner with `orka.issueDecomposition.v1`, whose result has `childIssues: [{title, body, labels}]` (`:740-742`). Its instruction says to return drafts only. The result moves the issue to `plan_ready` (`:1345-1346`), and nothing reads `childIssues` afterwards. A person copies each draft into an issue, links it, labels it and starts it.

[#1585] shows the cost. Its decomposition proposed five pieces: "a receipt-gated store fix, a dependent fenced cleanup path, a producer characterization, and two independent retry fixes". The five were then filed by hand as sub-issues [#1587] to [#1591] and each was labelled for implementation by hand, including [#1588], whose body says it depends on [#1587]. One plan mixed independent pieces with a dependent pair, and the dependent piece started before the piece it needs. [#1648] shows the other case: its plan proposed three changes, but also asked a maintainer to choose a destination, a retry ramp and a reset rule first, so it came back `needs_human`. A split that needs a decision isn't ready to file.

### What ADR 0082 already decides

- Pieces that build on each other become a stack of pull requests: layers that each build and merge on their own, bottom first (0082 section 7). A plan with more than one layer waits until a person sends `implement` again, and the issue's status comment shows the layers meanwhile (7.2). Stacks need `UntilMerged`, job Sessions and the review charter first, and are a later slice.
- "Split a big issue into separate issues instead of a stack" is rejected for dependent work, because a later piece couldn't build on an earlier one before that merged. The same entry keeps the decompose action for independent work.
- "Implement follow-ups automatically" is rejected, because each follow-up could file follow-ups of its own, "a chain nobody chose" (0082 3.4).
- A pull request Orka opened for an issue is owned under `UntilMerged` (0082 1.2), so each piece's pull request gets 0082's loop wherever that is on.

So the stack covers dependent pieces, and nothing yet covers independent ones beyond drafts.

### Who can approve

- A label or comment command records the sender's repository permission when it is accepted (`CommandEvent.Permission`, `pkg/storage/v1/monitor_types.go:400`; `recordRepositoryMonitorCommand` and `repositoryMonitorCommandActorPermission`, `internal/api/github_monitor_commands.go:217-280`, `:451-507`), and the event keeps the time intake recorded it, not the time the person acted on GitHub (`CommandEvent.CreatedAt`, `pkg/storage/v1/monitor_types.go:408`). The label trigger's minimum is `write` by default (`spec.triggers.github.labels.requireActorPermission`, `api/v1alpha1/repositorymonitor_types.go:314-319`); comment commands default to `maintain` (`spec.triggers.github.comments.requireActorPermission`, `:271-278`). Custom repository roles are read from GitHub's legacy `permission` field (`githubRepositoryPermissionFromResponse`, `internal/api/github_monitor_commands.go:509-515`), which reports a role built on `maintain` as `write`.
- An API command records `orka:monitors:operate`, an Orka authorization, not a repository role (`repositoryMonitorAPICommandPermission`, `internal/api/monitor_handlers.go:1307-1309`). An API `plan` needs only the operate scope; `implement` and `decompose` need the write scope (`repositoryMonitorCommandRequiresWrite`, `:1298-1305`).
- Comment intake ignores comments from bots (`githubCommentFromBot`, `internal/api/github_comment_commands.go:349-357`) and, for a person's token, from the identity the monitor posts as (`repositoryMonitorCommentFromMonitorIdentity`, `:359-399`). The only test it has for an application credential is an installation token's `ghs_` prefix (`:30`, `:366`). Label intake has no such checks (`handleRepositoryMonitorLabelCommand`, `internal/api/github_monitor_commands.go:57-108`), so a label the monitor added itself would be evaluated as a person's command.
- An issue is in a monitor's scope only while its labels pass `targets.issues` (`repositoryMonitorIssueCommandSkipReason`, `repositorymonitor_issue_inventory.go:448-462`), and label intake drops a command on an issue whose labels don't (`internal/api/github_monitor_commands.go:143-149`). The snapshot digest covers the title, the body and the labels, except `orka:*`, `orka-state:*`, the implement label and the pause labels (`repositorymonitor_issue_inventory.go:501`, `:541-560`). A command whose digest no longer matches the issue is blocked as `stale_command_snapshot` (`repositorymonitor_issue_actions.go:162-172`). Inventory resets an issue's phase to `discovered` whenever its digest changes, unless the issue is blocked for a reason `repositoryMonitorIssueInventoryBlockCanClear` doesn't clear (`repositorymonitor_issue_inventory.go:418-425`, `:518-535`).
- Implement commands wait for a free `maxActive` slot in a queue that starts the oldest accepted command first ([#1601], [#1656]; `repositoryMonitorOlderImplementationAwaitingSlot`, `repositorymonitor_command_queue.go:173-188`).

## Decision

### 1. Configuration

```yaml
spec:
  issueWorkflow:
    decomposition:
      mode: Off       # Off (default) | File | Implement
      maxChildren: 5  # 2..10
```

| Mode | A plan that splits the issue |
| --- | --- |
| `Off` | Is a hold, as today. The plan prompt doesn't offer the `decompose` status, and a result that uses it anyway is blocked like any status other than `ready`. The `decompose` command still returns drafts only. |
| `File` | Files each independent piece as a sub-issue of the original. A person starts the ones they want with their own command. |
| `Implement` | Files them, waits for a maintainer to approve the split, then labels and implements the pieces the approval covers (section 5). |

Validation rejects `File` and `Implement` unless `targets.issues.enabled` is true and a planner is set. It rejects `Implement` unless implementation is enabled, an implementer is set, `implementation.requirePlan` isn't false, since otherwise an `implement` command never plans, and label or comment commands are enabled, since only those record a repository role (section 5). `maxChildren` is at most 10 in the schema and again in the controller.

### 2. Independent pieces become sub-issues; dependent pieces stay together

- A plan may split an issue only into **children** that are independent: each can be implemented, reviewed and merged on the base branch by itself, in any order. There is no dependency field between children.
- Pieces that build on each other stay in one child. When that child's own plan proposes layers, 0082 section 7 applies to it, including 7.2's approval of a multi-layer plan by a person. Where stacks aren't on, that child must fit one implementation like any issue, or its plan is a hold.
- A plan proposes either children or 0082's layers, never both.
- On [#1585], the store fix and the cleanup path that depends on it would be one child, and the characterization and the two retry fixes three more.

### 3. The plan proposes children

**The result.** On a monitor whose mode isn't `Off`, the plan prompt names `orka.issuePlan.v2`. It adds a status, `decompose`, and a `children` list. Each child has:

| Field | Bound |
| --- | --- |
| `title` | One line, at most 120 characters |
| `summary` | At most 2,000 characters |
| `acceptanceCriteria` | 1 to 10 items, each at most 300 characters |
| `covers` | Indexes of the plan's own `acceptanceCriteria` this child delivers |
| `files` | 1 to `maxChangedFiles` repository-relative paths: exact files, or directories written with a trailing `/`. No glob characters (`*`, `?`, `[`, `{`). |

The plan itself gains a required `openQuestions` list, which a `decompose` result must carry and leave empty. A child has no labels, no free-form body, no question and no dependencies. The prompt states the limits, and the controller checks them again. The controller reads the status and the children from one parse: a single object whose `schemaVersion` is `orka.issuePlan.v2`. A result with more than one candidate object is rejected, not taken from the first JSON object as issue results are today (`repositoryMonitorIssueActionJSONPayload`, `repositorymonitor_issue_actions.go:1125-1134`). With decomposition on, the `decompose` command runs the planner with the same schema.

**Which commands file.** Only an `implement` or a `decompose` command files children; both need write access through every intake. A `decompose` result from a `plan` command is recorded and shown in the status comment as drafts, and files nothing. A later `implement` or `decompose` plans again. `latestCurrentIssuePlan` (`:2796-2808`) keeps returning only `ready` plans, so a split plan is never reused as the original's own implementation plan.

**The checks.** Before it files anything, the controller checks the plan's shape. Any failure files nothing and is a hold on the original (section 8):

1. **Depth and overlap.** The original isn't a child: the store doesn't record it as one, and GitHub doesn't list a parent for it while its body carries an `orka:decomposed-from` marker from any monitor. The original has no open decomposition of its own in the store, and no open sub-issue that carries an `orka:decomposed-from` marker from any monitor. It has no open pull request from an earlier implementation and no `security_sensitive` verdict on record. The plan doesn't list the `security` category.
2. **One monitor per original.** When more than one monitor that the controller sees has the original in scope with a mode other than `Off`, only the one created first files, as 0082 1.2 decides ownership, ordered by creation time and then by UID, since creation times can tie. The others hold with `decomposition_other_monitor` and report it in their condition.
3. **Current.** The snapshot digest the plan's record was made from is the original's digest now, and the result names the original (`repositoryMonitorIssueActionResultMismatch`, `:2856-2878`).
4. **Size.** It has between 2 and `maxChildren` children. A split into one is a `ready` plan.
5. **No open question.** `openQuestions` is present and empty. A plan that both splits and asks, as on [#1648], is `needs_human`, not `decompose`.
6. **Paths.** Child titles are distinct after sanitizing. Every path in `files` is normalized, inside the repository, allowed by `implementation.allowedPaths` (`repositoryMonitorImplementationPathAllowed`, `:1607-1617`), a directory only when `allowedPaths` is empty or one of its `/**` patterns covers the whole directory, and neither a repository control path nor a protected name (`internal/workspacedelta/policy.go`).
7. **Disjoint.** No path in one child's `files` equals, or lies under a directory in, another child's `files`. Generated files count: two children that regenerate the same file aren't independent.
8. **Coverage.** Every acceptance criterion of the plan is covered by exactly one child, and every child covers at least one.

The controller can't prove that two children don't depend on each other's behaviour. Disjoint files and one-to-one coverage are what it can check; the rest rests on the planner's claim, the maintainer's approval, each child's own plan and review, and the confinement in section 6.

### 4. Filing

**One call per child.** Children are filed in plan order. Each is created already a sub-issue of the original, in one call (GitHub's GraphQL `createIssue` with `parentIssueId`), so no crash can leave a child that exists but isn't linked. Nothing is labelled for implementation before the split is approved (section 5), and the approval waits until every child is filed.

**The body is rendered by the controller,** from the child's fields:

```markdown
Part <i> of <n> of #<original>, split from Orka's plan for that issue.

<summary>

### Acceptance criteria
- [ ] <criterion>

### Files
- `<path>`

<!-- orka:decomposed-from monitor=<monitor hash> parent=<original> plan=<plan record ID> index=<i> -->
```

The monitor hash is a short hash of the monitor's namespace and name, so the marker names the monitor without publishing its namespace.

**Model text is untrusted.** Every title and field passes `sanitizeRepositoryMonitorReviewText` (`repositorymonitor_publish.go:1057-1067`), which redacts secret-like values and neutralizes mentions, HTML comment delimiters and leading slash commands, so model text can't mention anyone, forge the marker or carry a comment command. On top of it, the controller drops URLs and neutralizes issue and pull request references (`#123`, `GH-123`, `owner/repo#123`), so filing adds no cross-reference to any other issue. The reference to the original is the only live reference, and the controller writes it. Paths are shown in code spans. Labels the model proposes are never read. Filing still notifies the repository's watchers, as any new issue does.

**Labels when filing.** Only when the forge credential is an installation token (section 5) does the monitor apply any label. Under `File`, and under `Implement` before the approval, it applies one at most: when `targets.issues.includeLabels` is set, its first entry other than the implement label, so that a person's command on the child is in scope. Otherwise it applies none, and the original's status says which label a person must add before a command on a child is accepted.

**Records.** A decomposition work action on the original, whose ID derives from the monitor UID, the original and the plan record ID, holds in its metadata the command that filed it, the identity the credential acted as at the first create, the original's title-and-body digest at filing, the last child's `created_at` on GitHub, the approval and its GitHub time once there is one, and, for each child, its index, its title-and-body digest, its issue number and ID, and how far it got: filed, labelled, command recorded, or why the approval didn't start it. Each create, label, comment and close call is a GitHub mutation record with an ID derived from the child's identity (monitor UID, original, plan record, index) and the operation. Monitor events record `decomposition_child_filed`, `decomposition_child_adopted`, `decomposition_held`, `decomposition_approved` and `decomposition_parent_closed`.

**Idempotence.** A mutation record alone doesn't stop a repeat: today a record that was started but never finished is sent again (`ensureRepositoryMonitorGitHubMutationStarted`, `repositorymonitor_issue_actions.go:1842-1856`, and the status comment after it, `:2686-2700`), and a store restored from an older snapshot has no record at all. So a create whose record succeeded is never repeated, and before every other create of child `i`, whatever its record says, the monitor searches the original's sub-issues and the repository's issues, open and closed, updated since the decomposition started, less ten minutes for clock skew. Any issue there that carries child `i`'s marker blocks the create, whoever wrote it:

- when its author is the monitor's identity and its title and body digest equal what the monitor files for child `i`, it is adopted. The monitor's identity is the login the first successful create returned, recorded in the work action. Until one has, it is the credential's own: a bot account for an installation token, or the `/user` login for a person's token;
- otherwise it is a hold, `decomposition_marker_conflict`, and nothing is created.

A marker alone never makes a child Orka's, and a changed credential never makes an earlier child invisible. Both listings must be complete; a listing that fails or is cut short is never followed by a create. Adding a label the child already has, or closing an issue already closed, changes nothing. So a re-run of the same plan, a controller restart, a replayed delivery or a continuation (section 8) files nothing new.

**After a store loss** the plan record is lost too, and a new plan gets a new record ID. Children filed before it are open sub-issues with an `orka:decomposed-from` marker, so check 1 holds the original with `decomposition_unrecorded_child`, whatever the credential. Nothing is filed or adopted until a person closes those children or takes them out of the original. Check 1's GitHub test also keeps each of them from decomposing. A child's pull request is recorded again as any issue's is ([#1531]).

### 5. Approving the split

Under `Implement`, no child is labelled or implemented until a maintainer approves the split, once per split, as 0082 7.2 makes a plan with more than one layer wait until a person sends `implement` again. Once every child is filed, the original's status comment lists the children and says that a maintainer's `implement` on the original starts them, or, when the forge credential isn't an installation token, that a person starts each child.

**The approval** is the first `implement` command on the original that:

1. came from a GitHub label or comment command and recorded a permission of `maintain` or `admin`. Intake already reads and records it. A custom role built on `maintain` reads as `write` and doesn't qualify;
2. was given on GitHub after the last child was created: its GitHub time, a comment's `created_at` or, for a label, the `created_at` of the matching `labeled` event in the original's events, is later than the last child's `created_at`. So it answers the split as filed, not a command given before the split existed or while it was still being filed. The command's `CreatedAt` doesn't count, since it is when intake recorded the command (`internal/api/github_monitor_commands.go:244`, `:268`), which a late or repeated delivery can push past filing. A command whose GitHub time can't be read doesn't approve. The work action records the time read;
3. isn't stale, and finds the original's title and body, read when the command is processed, still matching the digest recorded at filing, so it answers the text the split was made from.

A maintainer sends it as they send any `implement`: by adding the implement label again, after removing it if `consumeCommandLabels` is off, or with a comment command. The work action records it, with a `decomposition_approved` event. A `decompose` command, an API command and a `write` permission never approve. An `implement` that doesn't qualify starts nothing and is refused with `decomposition_awaiting_approval`, and the status comment says who can approve. After the approval, a later `implement` on the original starts nothing again (section 7); a person starts any child the approval didn't start with their own command on that child.

**What it starts.** Right after the approval, the monitor takes the children in plan order, and labels a child and records its command (section 6) only when all of these hold, read fresh for that child:

- the forge credential is a GitHub App installation token, the test comment intake already uses, so the labels the monitor adds come from a bot account that no person signs in as;
- the child is open, still a sub-issue of the original, and its title and body still match the digest of what the monitor filed, so nobody's later edit is implemented under the approval;
- the original is open, in the monitor's scope, not stopped, and carries no pause or protected label, as 0082 1.4 treats such a label as a person's stop.

A child that fails one of them isn't started, and the status comment says which. A label call that fails after section 8's retries ends the approval's pass there: that child and the ones after it aren't started, and the status comment names the call and its status. Either way, a person starts those children with their own commands, which record their own permission. The approval never waits for a child or retries one. A controller restart in the middle of the pass resumes it from the work action, which records when the pass ended; children with a recorded command are skipped and the rest are checked again.

**Labels.** The monitor applies only labels its own spec names: the implement label (`triggers.github.labels.issues.implement`, default `orka:implement`), and the scope label of section 4.

**The implement label from a bot is not a command.** On every monitor, label intake doesn't treat a `labeled` delivery that adds the implement label to an issue as a command when its sender is a bot, as comment intake already ignores bots' comments. It records the delivery as ignored. Pause labels and pull request label events are handled as today. With the installation-token rule above, no monitor on the repository, this one or another, evaluates the label this monitor adds. The command in section 6 is the only start.

### 6. Running the children

- **The child's command.** After labelling a child, the monitor records a command for it with the intent `implement`, a new source, `decomposition`, the approval's author and permission, and the child's snapshot digest from the read that section 5 just checked. Any later edit makes the command stale, as for any issue. Its ID derives from the child's identity and the approval, so a re-run finds it. Its run is queued as label intake queues one. The work action's metadata names the approval, the plan record and the index.
- **Then it is an ordinary issue.** It plans first, with the original's plan record as untrusted prior context. It has its own `maxAttemptsPerIssue`, waits for a `maxActive` slot in the same queue as every other implement command, and opens its own pull request, which closes the child. Under `UntilMerged`, that pull request is owned (0082 1.2), and its repairs follow the monitor's ordinary repair authority, as for any implementation's pull request. Unlike a stack's layers, which count once (0082 7.4), each child counts against `maxActive` and `maxAttemptsPerIssue` as its own issue.
- **Confinement.** An implementation for a `decomposition` command, whatever the mode now is, gets the child's `files` as its workspace's `AllowedPaths`, with each directory written as `<dir>/**`, in place of the list `repositoryMonitorApplyPatchPathLimits` copies from `implementation.allowedPaths` (`repositorymonitor_issue_actions.go:1585-1591`), and with control paths still denied. The runtime allows a path that any one pattern matches (`workspaceDeltaPathAllowed`, `workers/acp/supervisor/prompt_handlers.go:1580-1597`), so the child's list replaces the monitor's rather than narrowing it. So right before it creates that implementation Task, the monitor checks every entry against the monitor's current spec by section 3's check 6. An entry the spec no longer allows blocks the child with `decomposition_paths_not_allowed` and creates no Task; a person's own command on the child lifts it. A patch outside the child's files fails the existing path check and blocks the child. An implementation a person starts on a child, and every repair of a child's pull request, get the monitor's ordinary path policy.
- **Depth 1.** A child never decomposes. A `decompose` status in its plan, or a `decompose` command on it, is a hold on the child. Its plan may still propose 0082's layers: that is a stack of pull requests for one issue, not a decomposition, and it waits for a person under 0082 7.2.
- **The queue.** Children reserve no `maxActive` slots and get no priority. The queue starts them as it starts any accepted command, oldest first today. Each child's command names the approval, so a later ranking of the queue can place children by their original's place, or cap how many children of one original run at once. This record doesn't choose that order.

### 7. The decomposition's life, and closing the original

**The work action is the source of truth.** A decomposition is open from its first create until it ends. While it is open, the original's workflow phase is `decomposed`, which mirrors the work action for the CLI and the dashboard. The phase table gains transitions into `decomposed` from planning, `blocked` and `discovered`, and out of it to `blocked`, `complete` and `discovered`. The rules read the work action, not the phase, because inventory resets the phase whenever the issue's digest changes.

**While it is open,** the original's status comment, edited in place as [#1609] asks, lists each child with its state: filed, waiting for the approval, not started and why, queued, planning, implementing, its pull request, or closed and how. The original gets no implementation of its own. Before anything else, a command on the original is handled here:

- `implement`, while filing is incomplete or a hold is open, continues the decomposition (section 8). Under `Implement`, once every child is filed and until the approval, it is the approval when it qualifies (section 5). An `implement` that does neither is refused: with `decomposition_awaiting_approval` while the split waits for its approval, and with `decomposition_children_open` otherwise.
- `stop` and `resume` work as on any issue. A stopped original refuses every command but `resume`, and while it is stopped the monitor files, labels and closes nothing for it. The stop doesn't cancel the decomposition's work action, so the decomposition stays open, and filing cut short by a stop continues on the next `implement` after a `resume`. Neither reaches into the children: each child is its own issue, stopped by a `stop` on it.
- `plan` and `decompose` are refused with `decomposition_children_open`.

A refused command changes nothing else. It is recorded with its reason, as `implementation_already_active` is today (`repositorymonitor_issue_actions.go:201-206`), and doesn't block the original.

**The original closes as completed** when all of these hold, the last three read fresh from GitHub:

- every child of the plan was filed: each index has a succeeded or adopted create, no create is started but unresolved or waiting to retry, and no `decomposition_*` hold is open;
- the original's sub-issue listing is complete, non-empty, and every sub-issue in it, recorded or added later by a person, is closed as completed (`state_reason: completed`);
- the original is open, in the monitor's scope, carries no pause or protected label, and isn't stopped;
- the original's title and body still match the digest recorded at filing. Labels don't count.

A recorded child that a person took out of the original no longer counts: taking it out is how a person says the original doesn't need it. The monitor posts one comment listing the children and the pull requests that closed them, then closes the original. The comment carries a marker, `<!-- orka:decomposition-done monitor=<monitor hash> parent=<original> plan=<plan record ID> -->`, and before it is posted, and after any post whose outcome is unknown, the monitor looks for that marker on the original; a comment that carries it, from any author, counts as posted, so it is posted at most once. Once [#1611] lands, that comment is its hand-off to the requester.

**It ends** when the original closes, by the monitor or by a person, or when no recorded child is listed under the original any more. After it ends, the monitor files, labels and closes nothing more for it, and an original that is still open moves from `decomposed` to `discovered`, a transition the phase table gains, so it is an ordinary issue again. Children with a recorded command, and children a person starts, run on as ordinary issues.

**When the original changed.** If the original's title or body no longer matches the digest recorded at filing, the monitor doesn't close it, and no `implement` approves the split (section 5); a changed issue may ask for more than the children deliver. The status comment says so: a person starts the children they still want and closes the original when it is done. Children already started carry on.

**A child's outcome:**

- Closed as completed: counts towards closing the original.
- Closed for any other reason, such as `not_planned` or `duplicate`: a hold on the original that names the child. A person takes it out of the original, or reopens it. The other children carry on; they don't depend on it.
- Blocked, for example when it runs out of attempts or its patch leaves its files: it holds on the child, as any issue's block does, and the original's status shows it.
- Reopened: open again.
- Deleted, transferred or moved to another parent: it is no longer listed, so it no longer counts.

### 8. Failing closed

Any error while filing or closing stops the decomposition where it is, as a Needs-a-person hold on the original, the name 0082 7.1 uses for a plan that doesn't fit. A hold files, labels and closes nothing more. An error while the approval labels children ends the approval's pass instead (section 5): the children it hasn't started wait for a person's command, and filing and closing go on.

Forge rate limits and 5xx responses are the exception. The step is retried on the schedule failed reviews already use (`repositoryMonitorReviewFailedAttemptDelay`, `repositorymonitor_review_backoff.go:70-90`, from [#1552]: 1 minute doubling to 1 hour, with jitter), and its attempts are counted in the work action's metadata. A rate limit never becomes a hold. A 5xx on the same step three times in a row does. This adapts 0082 6.1 and 6.4, which pause owned pull requests behind a monitor-wide breaker: a decomposition makes a few calls in a burst, so a short per-step limit reaches a person sooner. Every retry of a create starts with section 4's search, so none creates a duplicate.

On an issue, a hold is today's `blocked` phase with a skip reason, shown in the status comment, and the decomposition work action carries the same cause. [#1610] turns it into a question to the requester; until then the status comment carries the question. When several causes hold at once, the first matching row wins, as in 0082 1.5.

| Cause | Skip reason | Question | Lifted by |
| --- | --- | --- | --- |
| Another monitor files for this original | `decomposition_other_monitor` | none; the monitor's condition names the other monitor | The other monitor's mode or scope changing |
| The original has an open sub-issue with an `orka:decomposed-from` marker the store doesn't account for (section 3, check 1), as after a store loss | `decomposition_unrecorded_child` | "Is `#<child>` part of this split? Orka has no record of filing it." | A person closing that issue or taking it out of the original, then a new `implement` or `decompose`, which plans again |
| An issue carries child `i`'s marker but can't be adopted: another author, or a title or body other than what the monitor files (section 4) | `decomposition_marker_conflict` | "Is `#<issue>` part of this split? It carries the marker of a piece Orka files, but Orka can't adopt it." | A person editing the marker out of that issue, or deleting or transferring it, then an `implement` on the original. Closing it or taking it out of the original doesn't lift it, since the search counts both |
| The plan fails a check in section 3 | `decomposition_invalid:<check>` | "Can you split this issue? Orka's plan proposed `<n>` pieces, but `<check>`." | A new `implement` or `decompose`, which plans again |
| The forge can't create sub-issues here | `decomposition_unavailable` | "Can you file these pieces by hand? Sub-issues aren't available here." | Filing by hand, or a new `implement` once they are available, which plans again |
| A create, list, label, comment or close call while filing or closing failed with anything but a rate limit or 5xx, or a 5xx three times | `decomposition_forge_error:<operation>` | "Can you check Orka's access to issues? `<operation>` failed with `<status>`." | An `implement` on the original |
| A listed child was closed for another reason | `decomposition_child_not_completed:<child>` | "Does this issue still need `#<child>`? It was closed as `<reason>`. Take it out of this issue if not." | A person taking it out of the original, or reopening it |

On a child, section 6 adds `decomposition_paths_not_allowed`, which a person's own command on the child lifts. Children the approval doesn't start aren't held: they wait as filed, and the status comment says why.

**Continuing.** An `implement` on the original, from any account the command authorization accepts, continues a decomposition whose filing is incomplete or that is held, from the store and the forge: it adopts what exists, files what is missing, and retries the step that failed. That includes filing cut short by a stop and a `resume`, or by a hold a person lifted through GitHub. It never plans again while the decomposition is open, and it labels nothing unless it is the approval (section 5).

### 9. How this fits ADR 0082

| 0082 | Here |
| --- | --- |
| Section 7: dependent pieces become a stack | Unchanged. A child that holds dependent pieces may become a stack (section 2). |
| 7.2: a plan with more than one layer waits until a person sends `implement` again | Followed for independent pieces: a split waits for one `implement` on the original after its children are filed (section 5). The approval takes `maintain` or `admin` through a label or comment, a higher bar than 7.2's, because one approval can start up to `maxChildren` issues that each count on their own (7.4 below). It comes after filing rather than before, so the approver judges the issues that will run (Alternatives considered). A child's own stack still waits for its own 7.2 approval. |
| Alternatives: "The decompose action still drafts child issues for work that really is independent" | Narrowed: with `File` or `Implement`, those drafts are filed as sub-issues, and under `Implement` are implemented once a maintainer approves the split. |
| 3.4: follow-up issues aren't implemented automatically | Unchanged. A child never decomposes, and every split waits for a maintainer's approval, so no chain forms. A follow-up issue is never a child. |
| 1.2: a pull request Orka opened for an issue is owned under `UntilMerged`; the monitor created first wins a conflict | Unchanged, and the same rule picks one monitor per original (section 3, check 2). |
| 1.5: a marker counts only with its author; values an agent produced are untrusted | Restated for issues (section 4). |
| 2.4: answers are read only from one schema-versioned object | Restated for plans that carry children (section 3). |
| 6.1, 6.4: forge errors pause owned work behind a monitor-wide breaker | Adapted for issues: a per-step retry limit on the review backoff (section 8). |
| 7.4: a stack counts once against `maxAttemptsPerIssue` and `maxActive` | Not applied. Children are separate issues and count separately (section 6). |

The monitor makes these calls through its existing GitHub client until the forge interface 0082 section 10 proposes exists, and they join it then. That interface would need these operations, besides its row "Create an issue, and list issues by author and marker":

| Operation | Used by |
| --- | --- |
| Create an issue as a sub-issue of another, in one call | 4 |
| List an issue's sub-issues with their state and close reason, and read an issue's parent | 3, 4, 5, 7 |
| List a repository's issues updated since a time | 4 |
| Add labels to an issue | 4, 5 |
| Read an issue's `labeled` events with their actor and time | 5 |
| Close an issue with a reason | 7 |

GitHub implements them with the GraphQL `createIssue` mutation's `parentIssueId`, the sub-issues API (`GET /repos/{owner}/{repo}/issues/{issue_number}/sub_issues`, `.../parent`) and the issues API. The monitor learns whether the forge supports sub-issues from its first sub-issue listing on the original, before it creates anything. A repository or server without them is `decomposition_unavailable`, and the monitor's condition says so.

### 10. Measuring it

On the fixed set [#1555] uses, before and after:

- **Person actions per split issue:** commands a person sends on the original or its children beyond the starting `implement` and the approval, other than those that answer a hold.
- **Duplicates:** children filed twice (target 0), and children adopted.
- **Outcomes:** children closed as completed, closed otherwise, taken out, not started by the approval and why, or blocked, and how many were blocked by confinement.
- **Time** from the starting command to the last child filed, from then to the approval, and from the approval to the original's closing.
- **Tokens per merged child pull request.**

## Alternatives considered

- **Amend ADR 0082 instead of writing a new record.** 0082 is Proposed, so it could be edited. But none of its rules has to change: it rejected separate issues only for dependent work and left independent work open, and this record fills that in. Decomposition works on any monitor and doesn't need ownership, job Sessions or the charter, which 0082's section 7 waits for, and this record restates or adapts the few rules it borrows, so it can be accepted and built on its own. 0082 already decides more than a dozen issues, and its slices are being built against it. 0082 itself answers proposed records without amending them (0078 and 0079). And each record holds one decision.
- **Always stack.** A stack orders its layers, and each layer waits for the one below to pass review (0082 7.3). Independent pieces gain nothing from the order and lose running side by side, and a hold on one layer stops new layers above it (7.4). Stacks also need `UntilMerged` and a forge with native stacks for more than one open layer. As issues, independent pieces can each be picked up, stopped, discussed or done by hand, and GitHub shows their progress on the original.
- **Let the command that started the work start the children.** A maintainer's `implement` whose plan split the issue would label and implement the children with no further command. Whether a person approves would then depend on whether the planner called the pieces independent or layers, against 0082 7.2. And the command would be given before anyone saw the split, so its authority would have to be read again before each child, bound to the text the split came from, and withdrawn and restored through `stop`, `resume` and re-runs while the children wait for slots. An approval given after filing answers the split as it stands, once, and needs none of that.
- **Approve the plan before filing, as 0082 7.2 approves layers before opening them.** The approver would judge drafts in a status comment, and the monitor would then file and start the children at once. Filing first lets the approver judge the issues that will run, as GitHub shows them, and lets people shape the split before approving it, by taking a child out of the original, editing it so the approval skips it, or starting it by hand, without planning again. `File` and `Implement` then file the same way at the same point. 7.2 approves before opening because opening a layer runs an implementation; filing an issue runs no model.
- **Always ask a person to start each piece.** It costs one action per piece instead of one per split, and asking again for each piece is the restart that [#1555] counts. It stays available as `File`, and for any child the approval doesn't start.
- **Let the model file issues itself.** The model would choose labels, including the implement label, mentions, references, how many issues and whether to split again, with no provenance or idempotence, so a retry files duplicates. And the runtime would need a forge credential, which the clean-room boundary keeps out of it (ADR 0063, "Workspace/Publisher service boundary"). The controller files from a checked result instead.
- **Dependencies between children, started in order as each merges.** It repeats 0082 section 7 with a slower mechanism: each dependent piece waits for a person's merge before it can start, and ordering issues needs scheduling state across issues. 0082 already rejected separate issues for dependent work. Dependent pieces stay in one child.
- **Run the pieces without filing issues.** People couldn't see, discuss, stop or take over a piece, and each pull request needs an issue to close.
- **Accept `write` as the approval.** `write` is the label trigger's default bar for one implementation. One approval can start up to `maxChildren` implementations that each count on their own, so it takes `maintain`, the role GitHub gives people who manage a repository without admin rights.
- **Let `resume` answer holds.** A `resume` that released a child or accepted a changed original would answer whichever hold happened to be current, including one the person didn't mean, such as a stop. GitHub state answers each hold instead: taking a child out of the original, reopening it, or closing the original by hand.

## Consequences

- A split whose pieces are independent costs two commands from people, the `implement` that plans and a maintainer's approval, and can then end in up to `maxChildren` merged pull requests. Orka still never merges.
- Spend per approved split can grow up to `maxChildren` times one implementation. `maxChildren`, each child's `maxAttemptsPerIssue`, `maxActive` and, once it lands, the proposed ADR 0079's token budgets bound it.
- A split that needs a decision, or whose pieces overlap, still stops for a person, now with the reason.
- Plans must name the files each piece changes, generated files included. A child whose change needs a file it didn't name stops for a person.
- Each decomposition publishes up to ten issues under the application's name before anyone approves it. None mentions anyone or cross-references another issue, but repository watchers see them as they see any new issue.
- New surfaces to maintain: `spec.issueWorkflow.decomposition`; `orka.issuePlan.v2` with `decompose`, `children` and `openQuestions`; the controller's shape checks; the decomposition work action and its mutation records; the approval and the checks before each child starts; the `decomposition` command source and confinement; label intake's rule for the implement label from bots; the `decomposed` phase and its transitions; closing the original and its comment; the sub-issue, label and close calls; and the holds of section 8.

## Impact on existing installations

- **Default.** `mode` defaults to `Off`. Plans and the `decompose` command behave exactly as today.
- **Label intake, on every monitor.** A bot that adds the implement label to an issue no longer starts a command, as a bot's comment already doesn't. An automation that does that under a bot account stops starting work; it can add the label as a person or send a command. Pause labels and pull request labels are unaffected.
- **`File`.** The forge credential needs to write issues, which the status comment already needs, and the repository needs sub-issues. Without them, a split is `decomposition_unavailable`, much as today's hold. With a person's token, children are filed without any label.
- **`Implement`.** The forge credential must be a GitHub App installation token. With any other token, an approval starts no child, and the monitor's condition says why.
- **Changing the mode.** Setting `Off` stops filing, approving and closing for every decomposition; moving from `Implement` to `File` stops approving. Child commands already recorded are commands like a person's: they run on, confined to their files, and a person stops each with `stop` on the child, or an operator suspends the monitor.
- **Storage:** no `ContractRevision` change. The decomposition is a work action with metadata, filing and closing are mutation records, child starts are command events with the existing `implement` intent and a new source value, `decomposed` is a new phase value, and the rest are monitor events.
- **Upgrade order:** apply the CRD before the controller, as for any new field. The label-intake rule ships a release before the monitor labels children.
- **Rollback.** An older controller ignores the field. It reads a plan with status `decompose` as not ready and blocks the issue, so nothing is filed. Children already filed stay. A child command already recorded runs as an ordinary `implement` under the monitor's path policy, as the approver's own command on that child would, without confinement. It never closes an original. Its phase table has no `decomposed`, so a command on an original in that phase is blocked as `phase_transition_not_allowed` until inventory resets the phase. Its label intake evaluates the implement label from a bot again, but it adds none to children.

## Known limitations and open questions

These are known gaps, left for the slices or a later record:

- **Coverage is the planner's claim.** The controller checks that every acceptance criterion goes to exactly one child, not that the criteria cover the issue; the approver judges that. If 0082 7.2's plan review lands, a decomposition can use it before filing.
- **Independence is checked by files only.** Two children with disjoint files can still depend on each other's behaviour. The approver, a child's own plan, review and CI are what catch that.
- **Confinement covers the approved implementation only.** Repairs of a child's pull request, and implementations a person starts, use the monitor's path policy, so they can still touch a sibling's file. That shows as a conflict on whichever pull request merges second, handled like any other conflict.
- **Stopping a whole split.** A `stop` on the original stops its filing, approval and closing, not children already started; each child needs its own `stop`. A later revision could let a stop on the original also cancel its children's commands that have no Task yet.
- **Monitors the controller can't see.** Check 2 compares monitors one controller watches. Monitors on the same repository under separate controllers can still race once; check 1's marker test stops the second from filing after the first has.
- **Fairness in the queue.** One approval can take every free `maxActive` slot. The ranking work for the queue should decide whether children inherit their original's place or are capped per original.
- **Operators.** An API command can't approve a split. A later revision could add an explicit operator opt-in.
- **Custom roles.** A custom repository role built on `maintain` reads as `write`, so it can't approve a split. Reading GitHub's `role_name` with the role's base would fix that for every check that reads a permission.
- **An implementation that finds its plan too broad** still stops as today. Whether the monitor should then plan once more for decomposition by itself is open.
- **A child's stack.** Under 0082 7.2, a child whose plan proposes layers waits for its own approval, even though a maintainer approved the split. Whether the split's approval should cover it is open.
- **Copied markers.** Anyone who can open an issue can copy a child's marker into it and hold the decomposition with `decomposition_marker_conflict`. That fails closed; a maintainer edits the marker out.
- **Accepting an edited child.** After a create whose outcome was unknown, a person's edit to the child Orka filed makes it impossible to adopt. The only way out is to edit the marker out, and the piece is then filed again; a maintainer can't accept the edited child instead.
- **Restores from older snapshots.** Section 4's search starts when the decomposition started. A store restored from a snapshot taken before its work action existed can then miss a child a person already took out of the original, and file that piece again. Starting the search at the plan record's creation would close that.
- **Other installations.** No monitor evaluates the label this monitor adds only where every controller watching the repository runs the new label-intake rule. An older or separate installation on the same repository still would.
- **Forge limits.** GitHub allows at most 100 sub-issues per issue and links sub-issues across repositories of one owner. This record files children only in the monitor's repository, and a full parent is `decomposition_forge_error`.

## Slices

Each slice maps to an issue.

- [ ] Label intake doesn't treat the implement label from a bot as a command, on every monitor; ships first: [#1699]
- [ ] The `decompose` plan status and `children` with the controller's checks, filing as sub-issues with search and adoption, the scope label, the decomposition work action and the `decomposed` phase, commands on the original, closing it and its comment, child outcomes and the holds: [#1699]
- [ ] `Implement`: the approval and the checks before each child starts, the implement label, `decomposition` commands, and confinement with its path check: [#1699]
- [ ] Questions on the original instead of a status line: [#1610]
- [ ] Ranking children in the implementation queue: new issue needed, after the queue's own ranking design ([#1601], [#1656])

[#1699]: https://github.com/orka-agents/orka/issues/1699
[#1531]: https://github.com/orka-agents/orka/issues/1531
[#1544]: https://github.com/orka-agents/orka/issues/1544
[#1546]: https://github.com/orka-agents/orka/issues/1546
[#1552]: https://github.com/orka-agents/orka/pull/1552
[#1555]: https://github.com/orka-agents/orka/issues/1555
[#1585]: https://github.com/orka-agents/orka/issues/1585
[#1587]: https://github.com/orka-agents/orka/issues/1587
[#1588]: https://github.com/orka-agents/orka/issues/1588
[#1591]: https://github.com/orka-agents/orka/issues/1591
[#1601]: https://github.com/orka-agents/orka/issues/1601
[#1609]: https://github.com/orka-agents/orka/issues/1609
[#1610]: https://github.com/orka-agents/orka/issues/1610
[#1611]: https://github.com/orka-agents/orka/issues/1611
[#1648]: https://github.com/orka-agents/orka/issues/1648
[#1656]: https://github.com/orka-agents/orka/pull/1656
